package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ExecutionInput 创建执行入参。
type ExecutionInput struct {
	ExpectedHash   string          `json:"expected_hash,omitempty"`
	Policy         model.JobPolicy `json:"policy"`
	RetryOf        uint64          `json:"retry_of,omitempty"`
	DispatchBefore *time.Time      `json:"-"`
	attempt        int
	JobType        string         `json:"job_type"`
	ScriptID       uint64         `json:"script_id"`
	PlaybookID     uint64         `json:"playbook_id"`
	Version        int            `json:"version"`
	Params         map[string]any `json:"params"`
	Selector       TargetSelector `json:"selector"`
	ApprovalToken  string         `json:"approval_token"`
	TriggerSource  string         `json:"trigger_source"`
	// ScheduleID 由调度器内部填充（trigger_source=schedule），API 入参不接受。
	ScheduleID uint64 `json:"-"`
}

// ExecutionTargetView 执行目标视图（附带结构化 result）。
type ExecutionTargetView struct {
	*model.JobExecutionTarget
	Result json.RawMessage `json:"result,omitempty"`
}

// ExecutionView 执行详情。
type ExecutionView struct {
	*model.JobExecution
	Targets []ExecutionTargetView     `json:"targets"`
	Steps   []*model.JobExecutionStep `json:"steps,omitempty"`
}

// preparedExecution 创建执行前的解析结果（同样用于审批绑定，保证两边
// 绑定内容完全一致）。
type preparedExecution struct {
	Policy        model.JobPolicy
	Materials     map[int]jobMaterial
	Attempt       int
	JobType       string
	RefID         uint64
	Version       int
	Template      string
	Script        *model.JobScript
	ScriptVersion *model.JobScriptVersion
	Steps         []*model.JobPlaybookStep
	ScriptEnvs    map[int]map[string]string
	Timeouts      map[int]int
	Targets       []TargetInfo
	TargetHash    string
	Risk          RiskAssessment
	Binding       json.RawMessage
}

func (s *Service) prepareExecution(ctx context.Context, operator *model.User, projectID uint64,
	in ExecutionInput,
) (*preparedExecution, error) {
	if !explicit(in.Selector) {
		return nil, apperrors.BadRequest("select targets or set all explicitly")
	}
	policy, err := normalizePolicy(in.Policy)
	if err != nil {
		return nil, err
	}
	jobType := strings.ToLower(strings.TrimSpace(in.JobType))
	if jobType == "" {
		if in.PlaybookID > 0 {
			jobType = model.JobTypePlaybook
		} else {
			jobType = model.JobTypeScript
		}
	}
	targets, err := s.resolveTargets(ctx, operator, projectID, in.Selector)
	if err != nil {
		return nil, err
	}
	if len(targets) > 5000 {
		return nil, apperrors.BadRequest("at most 5000 targets")
	}
	for _, t := range targets {
		if t.ResourceID == "" || t.Status != model.AgentStatusAllowed {
			return nil, apperrors.BadRequest("target not allowed or missing identity")
		}
	}
	if len(targets) == 0 {
		return nil, apperrors.BadRequest("no targets matched the selector")
	}
	rules, err := s.repo.ListDangerRules(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load danger rules failed", err)
	}
	th := targetHash(targets)
	plan := &preparedExecution{Policy: policy, Materials: map[int]jobMaterial{}, Attempt: 1, JobType: jobType, Targets: targets, TargetHash: th,
		ScriptEnvs: map[int]map[string]string{}, Timeouts: map[int]int{}}
	switch jobType {
	case model.JobTypeScript:
		script, err := s.loadScript(ctx, projectID, in.ScriptID)
		if err != nil {
			return nil, err
		}
		if script.Status != model.JobScriptStatusPublished {
			return nil, apperrors.BadRequest("job script is not published")
		}
		version := in.Version
		if version <= 0 {
			version = script.CurrentVersion
		}
		if version <= 0 {
			return nil, apperrors.BadRequest("job script has no published version")
		}
		ver, err := s.repo.GetScriptVersion(ctx, script.ID, version)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.NotFound("job script version not found")
			}
			return nil, apperrors.Wrap(apperrors.CodeDBError, "load job script version failed", err)
		}
		specs, err := ParseParamSchema(ver.ParamSchemaJSON)
		if err != nil {
			return nil, apperrors.BadRequest(err.Error())
		}
		params := in.Params
		if params == nil {
			params = map[string]any{}
		}
		env, err := RenderParams(specs, params)
		if err != nil {
			return nil, apperrors.BadRequest(err.Error())
		}
		plan.RefID, plan.Version, plan.Template = script.ID, ver.Version, "job.script"
		plan.Script, plan.ScriptVersion = script, ver
		plan.Materials[1] = jobMaterial{Script: script, Version: ver}
		plan.ScriptEnvs[1] = env
		plan.Timeouts[1] = ver.DefaultTimeoutSec
		plan.Risk = classifyVersion(ver, env, script.RiskLevel, rules)
		raw, _ := json.Marshal(map[string]any{
			"job_type": "script", "script_id": script.ID, "version": ver.Version,
			"target_hash": th, "params": params, "content_hash": sha256Hex([]byte(ver.Content)), "interpreter": ver.Interpreter, "timeout": ver.DefaultTimeoutSec, "env": env,
			"policy": policy, "retry_of": in.RetryOf, "level": plan.Risk.Level,
		})
		plan.Binding = raw
	case model.JobTypePlaybook:
		pb, err := s.loadPlaybook(ctx, projectID, in.PlaybookID)
		if err != nil {
			return nil, err
		}
		version := in.Version
		if version <= 0 {
			version = pb.CurrentVersion
		}
		pv, err := s.repo.GetPlaybookVersion(ctx, pb.ID, version)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.NotFound("job playbook version not found")
			}
			return nil, apperrors.Wrap(apperrors.CodeDBError, "load job playbook version failed", err)
		}
		steps, err := s.repo.ListPlaybookSteps(ctx, pv.ID)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "load job playbook steps failed", err)
		}
		if len(steps) == 0 {
			return nil, apperrors.BadRequest("job playbook has no steps")
		}
		plan.RefID, plan.Version, plan.Template = pb.ID, pv.Version, "job.playbook"
		plan.Steps = steps
		combined := RiskAssessment{DeclaredLevel: NormalizeRiskLevel(pb.RiskLevel), Level: NormalizeRiskLevel(pb.RiskLevel)}
		stepBindings := make([]map[string]any, 0, len(steps))
		usedParams := map[string]bool{}
		for _, st := range steps {
			if st.StepType == model.JobStepFile {
				art, err := dao.NewArtifactRepository().GetByID(ctx, st.ArtifactID)
				if err != nil || art.ProjectID != projectID || art.Source == "agent" || len(art.SHA256) != 64 {
					return nil, apperrors.Forbidden("file artifact is not available in this project")
				}
				for _, t := range targets {
					if !t.Capabilities.Distribute {
						return nil, apperrors.BadRequest(fmt.Sprintf("主机 #%d 未声明文件分发能力，请核对节点策略并刷新清单", t.AgentID))
					}
				}
				plan.Materials[st.Ordinal] = jobMaterial{File: art, Path: st.TargetPath}
				plan.Timeouts[st.Ordinal], err = normalizeTimeout(st.TimeoutSec)
				if err != nil {
					return nil, err
				}
				fileRisk := ClassifyRisk(st.TargetPath, nil, model.JobRiskL2, rules)
				if RiskRank(fileRisk.Level) > RiskRank(combined.Level) {
					combined.Level = fileRisk.Level
				}
				combined.Blocked = combined.Blocked || fileRisk.Blocked
				combined.Matches = append(combined.Matches, fileRisk.Matches...)
				stepBindings = append(stepBindings, map[string]any{
					"ordinal": st.Ordinal, "step_type": model.JobStepFile,
					"artifact_id": st.ArtifactID, "target_path": st.TargetPath, "sha256": art.SHA256, "timeout": plan.Timeouts[st.Ordinal], "continue": st.ContinueOnError,
				})
				continue
			}
			if st.StepType != model.JobStepScript && st.StepType != model.JobStepCheck {
				return nil, apperrors.BadRequest(fmt.Sprintf("step %d: unsupported step_type %q", st.Ordinal, st.StepType))
			}
			script, err := s.loadScript(ctx, projectID, st.ScriptID)
			if err != nil {
				return nil, err
			}
			if script.Status != model.JobScriptStatusPublished {
				return nil, apperrors.BadRequest(fmt.Sprintf("step %d: script %d is not published", st.Ordinal, script.ID))
			}
			verNum := st.ScriptVersion
			if verNum <= 0 {
				verNum = script.CurrentVersion
			}
			ver, err := s.repo.GetScriptVersion(ctx, script.ID, verNum)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, apperrors.NotFound(fmt.Sprintf("step %d: script version not found", st.Ordinal))
				}
				return nil, apperrors.Wrap(apperrors.CodeDBError, "load script version failed", err)
			}
			specs, err := ParseParamSchema(ver.ParamSchemaJSON)
			if err != nil {
				return nil, apperrors.BadRequest(err.Error())
			}
			params, err := NormalizeParams(json.RawMessage(st.ParamsTemplateJSON))
			if err != nil {
				return nil, apperrors.BadRequest(err.Error())
			}
			params = mergeStepParams(specs, params, in.Params, usedParams)
			env, err := RenderParams(specs, params)
			if err != nil {
				return nil, apperrors.BadRequest(fmt.Sprintf("step %d: %v", st.Ordinal, err))
			}
			assess := classifyVersion(ver, env, script.RiskLevel, rules)
			if RiskRank(assess.Level) > RiskRank(combined.Level) {
				combined.Level = assess.Level
			}
			if assess.Blocked {
				combined.Blocked = true
			}
			combined.Matches = append(combined.Matches, assess.Matches...)
			plan.Materials[st.Ordinal] = jobMaterial{Script: script, Version: ver}
			plan.ScriptEnvs[st.Ordinal] = env
			timeout := st.TimeoutSec
			if timeout <= 0 {
				timeout = ver.DefaultTimeoutSec
			}
			plan.Timeouts[st.Ordinal] = timeout
			stepBindings = append(stepBindings, map[string]any{
				"ordinal": st.Ordinal, "script_id": script.ID,
				"script_version": ver.Version, "params": params, "content_hash": sha256Hex([]byte(ver.Content)), "interpreter": ver.Interpreter, "timeout": timeout, "step_type": st.StepType, "env": env, "continue": st.ContinueOnError,
			})
		}
		for k := range in.Params {
			if !usedParams[k] {
				return nil, apperrors.BadRequest(fmt.Sprintf("unknown playbook param %q", k))
			}
		}
		combined.RequiresApproval = RiskRank(combined.Level) >= 2
		plan.Risk = combined
		execParams := in.Params
		if execParams == nil {
			execParams = map[string]any{}
		}
		raw, _ := json.Marshal(map[string]any{
			"job_type": "playbook", "playbook_id": pb.ID, "version": pv.Version,
			"target_hash": th, "params": execParams, "steps": stepBindings, "policy": policy, "retry_of": in.RetryOf, "level": combined.Level,
		})
		plan.Binding = raw
	default:
		return nil, apperrors.BadRequest("job_type must be script or playbook")
	}
	if in.ExpectedHash != "" && in.ExpectedHash != sha256Hex(plan.Binding) {
		return nil, apperrors.BadRequest("execution preview changed; review again")
	}
	if plan.Risk.Blocked {
		return nil, apperrors.Forbidden(blockedMessage(plan.Risk))
	}
	if in.RetryOf != 0 && in.attempt == 0 {
		previous, err := s.retryInput(ctx, projectID, in.RetryOf)
		if err != nil {
			return nil, err
		}
		if plan.JobType != previous.JobType || plan.Version != previous.Version || plan.RefID != max(previous.PlaybookID, previous.ScriptID) || !sameRetry(previous, in, targets) {
			return nil, apperrors.Forbidden("retry differs from failed target snapshot")
		}
		plan.Attempt = previous.attempt
	}
	return plan, nil
}

// PreviewAction describes the immutable material in a step. The preview never
// emits environment values or embeds a full artifact in the HTTP response.
type PreviewAction struct {
	Name        string `json:"name"`
	Type        string `json:"step_type"`
	Timeout     int    `json:"timeout_sec"`
	Continue    bool   `json:"continue_on_error"`
	ScriptID    uint64 `json:"script_id,omitempty"`
	Version     int    `json:"script_version,omitempty"`
	Interpreter string `json:"interpreter,omitempty"`
	ArtifactID  uint64 `json:"artifact_id,omitempty"`
	TargetPath  string `json:"target_path,omitempty"`
	SHA256      string `json:"sha256"`
}

func (p *preparedExecution) previewActions() []PreviewAction {
	out := make([]PreviewAction, 0, len(p.Materials))
	for n := 1; n <= len(p.Materials); n++ {
		m := p.Materials[n]
		item := PreviewAction{Type: model.JobStepScript, Timeout: p.Timeouts[n]}
		if m.Version != nil {
			item.Name = m.Script.Name
			item.ScriptID = m.Script.ID
			item.Version = m.Version.Version
			item.Interpreter = m.Version.Interpreter
			item.SHA256 = sha256Hex([]byte(m.Version.Content))
		} else if m.File != nil {
			item.ArtifactID = m.File.ID
			item.TargetPath = m.Path
			item.SHA256 = m.File.SHA256
		}
		if len(p.Steps) >= n {
			step := p.Steps[n-1]
			item.Type = step.StepType
			item.Name = step.Name
			item.Continue = step.ContinueOnError
		}
		out = append(out, item)
	}
	return out
}

// ExecutionPreview describes precisely the normalized inputs used for approval.
// ExpectedHash lets a caller reject drift even for read-only jobs.
type ExecutionPreview struct {
	Actions []PreviewAction `json:"actions"`
	Hash    string          `json:"hash"`
	Version int             `json:"version"`
	Policy  model.JobPolicy `json:"policy"`
	Targets []TargetInfo    `json:"targets"`
	Risk    RiskAssessment  `json:"risk"`
	Steps   int             `json:"steps"`
}

func (s *Service) PreviewExecution(ctx context.Context, u *model.User, project uint64, in ExecutionInput) (*ExecutionPreview, error) {
	if err := s.requireProjectAdmin(ctx, u, project); err != nil {
		return nil, err
	}
	if in.RetryOf != 0 {
		prev, err := s.retryInput(ctx, project, in.RetryOf)
		if err != nil {
			return nil, err
		}
		in = prev
	}
	prep, err := s.prepareExecution(ctx, u, project, in)
	if err != nil {
		return nil, err
	}
	return &ExecutionPreview{Actions: prep.previewActions(), Hash: sha256Hex(prep.Binding), Version: prep.Version, Targets: prep.Targets, Policy: prep.Policy, Risk: prep.Risk, Steps: max(1, len(prep.Steps))}, nil
}

// CreateExecution 创建作业执行。L2+ 风险必须携带 job.execute 一次性审批凭证。
func (s *Service) CreateExecution(ctx context.Context, operator *model.User, projectID uint64,
	in ExecutionInput,
) (*ExecutionView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	plan, err := s.prepareExecution(ctx, operator, projectID, in)
	if err != nil {
		return nil, err
	}
	trigger := strings.ToLower(strings.TrimSpace(in.TriggerSource))
	if trigger == "" {
		trigger = model.JobTriggerManual
	}
	if trigger != model.JobTriggerManual && trigger != model.JobTriggerAPI && (trigger != model.JobTriggerSchedule || in.ScheduleID == 0) {
		return nil, apperrors.BadRequest("invalid trigger_source")
	}
	if in.ScheduleID > 0 && plan.Risk.RequiresApproval {
		return nil, apperrors.Forbidden("unattended job requires manual approval")
	}
	var cred *model.ApprovalCredential
	if plan.Risk.RequiresApproval {
		token := strings.TrimSpace(in.ApprovalToken)
		if token == "" {
			approval.RejectedCounter(approval.ActionJobExecute, approval.ReasonMissing)
			return nil, apperrors.Forbidden("this job requires a one-time approval credential bound to params and targets; grant one via POST .../job-executions/approvals")
		}
		consumed, cerr := approval.Consume(ctx, approval.ConsumeInput{
			Token: token, Action: approval.ActionJobExecute, ProjectID: projectID, AgentID: 0,
			Template: plan.Template, DurationSec: 0, Params: plan.Binding,
		})
		if cerr != nil {
			if approval.IsRejected(cerr) {
				return nil, apperrors.Forbidden(cerr.Error())
			}
			return nil, apperrors.Wrap(apperrors.CodeDBError, "consume approval credential failed", cerr)
		}
		reviewer, reviewErr := s.activeAdmin(ctx, projectID, consumed.GrantedByID)
		if reviewErr != nil || plan.Risk.Level == model.JobRiskL3 && !reviewer.IsSuperAdmin {
			return nil, apperrors.Forbidden("reviewer no longer authorized")
		}
		cred = consumed
	}
	now := s.nowFn().UTC()
	paramsJSON := "{}"
	if in.Params != nil {
		if raw, merr := json.Marshal(in.Params); merr == nil {
			paramsJSON = string(raw)
		}
	}
	selectorJSON, _ := json.Marshal(in.Selector)
	exec := &model.JobExecution{
		Revision: 1, CurrentStep: 1, Policy: plan.Policy, BindingHash: sha256Hex(plan.Binding), RetryOf: in.RetryOf, Attempt: plan.Attempt, DispatchBefore: in.DispatchBefore,
		ProjectID: projectID, JobType: plan.JobType, RefID: plan.RefID, RefVersion: plan.Version,
		TriggerSource: trigger, ScheduleID: in.ScheduleID, OperatorID: operator.ID, OperatorName: operatorName(operator),
		RiskLevel: plan.Risk.Level, ParamsJSON: paramsJSON, SelectorJSON: string(selectorJSON),
		TargetHash: plan.TargetHash, Status: model.JobExecPending, TargetTotal: len(plan.Targets),
		CreatedAt: now, UpdatedAt: now,
	}
	if cred != nil {
		exec.ApprovalHash = cred.ParamsHash
		exec.ApprovalID, exec.ReviewerID = cred.ID, cred.GrantedByID
	}
	targetRows := make([]*model.JobExecutionTarget, 0, len(plan.Targets))
	for _, t := range plan.Targets {
		targetRows = append(targetRows, &model.JobExecutionTarget{
			AgentID: t.AgentID, ResourceID: t.ResourceID, Hostname: t.Hostname, IP: t.IP,
			State: model.JobTargetPending, ExitCode: -1, UpdatedAt: now,
		})
	}
	steps := make([]*model.JobExecutionStep, 0, len(plan.Steps))
	for _, st := range plan.Steps {
		steps = append(steps, &model.JobExecutionStep{Ordinal: st.Ordinal, StepType: st.StepType, Name: st.Name, ContinueOnError: st.ContinueOnError, Status: model.JobTargetPending})
	}
	if err := s.repo.CreateExecution(ctx, exec, targetRows, steps...); err != nil {
		s.refundApproval(ctx, cred)
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create job execution failed", err)
	}
	if cred != nil {
		approval.RecordCoverage(approval.ActionJobExecute, true)
	}
	if err := s.dispatchWave(ctx, operator, exec, plan, targetRows); err != nil && !errors.Is(err, errStaleWave) {
		s.failPending(ctx, exec, err)
		return nil, err
	}
	return s.GetExecution(ctx, operator, projectID, exec.ID)
}

func (s *Service) refundApproval(ctx context.Context, cred *model.ApprovalCredential) {
	if cred == nil {
		return
	}
	_ = approval.Refund(ctx, cred)
}

// GetExecution returns the last committed projection. GET never dispatches work.
func (s *Service) GetExecution(ctx context.Context, operator *model.User, projectID, executionID uint64) (
	*ExecutionView, error,
) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, err
	}
	exec, err := s.loadExecution(ctx, projectID, executionID)
	if err != nil {
		return nil, err
	}
	return s.executionView(ctx, exec)
}

func (s *Service) loadExecution(ctx context.Context, projectID, executionID uint64) (*model.JobExecution, error) {
	exec, err := s.repo.GetExecution(ctx, executionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("job execution not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load job execution failed", err)
	}
	if exec.ProjectID != projectID {
		return nil, apperrors.Forbidden("job execution does not belong to this project")
	}
	return exec, nil
}

func (s *Service) executionView(ctx context.Context, exec *model.JobExecution) (*ExecutionView, error) {
	targets, err := s.repo.ListExecutionTargets(ctx, exec.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list execution targets failed", err)
	}
	steps, err := s.repo.ListExecutionSteps(ctx, exec.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list execution steps failed", err)
	}
	view := &ExecutionView{JobExecution: exec, Targets: make([]ExecutionTargetView, 0, len(targets))}
	for _, t := range targets {
		item := ExecutionTargetView{JobExecutionTarget: t}
		if strings.TrimSpace(t.ResultJSON) != "" && json.Valid([]byte(t.ResultJSON)) {
			item.Result = json.RawMessage(t.ResultJSON)
		}
		view.Targets = append(view.Targets, item)
	}
	if len(steps) > 0 {
		for _, st := range steps {
			if st.TaskIDsJSON != "" {
				_ = json.Unmarshal([]byte(st.TaskIDsJSON), &st.TaskIDs)
			}
		}
		view.Steps = steps
	}
	return view, nil
}

// ListExecutions 执行列表。
func (s *Service) ListExecutions(ctx context.Context, operator *model.User, projectID uint64,
	status, jobType string, page, pageSize int,
) ([]*model.JobExecution, int64, error) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, 0, err
	}
	rows, total, err := s.repo.ListExecutions(ctx, projectID, strings.ToLower(strings.TrimSpace(status)),
		strings.ToLower(strings.TrimSpace(jobType)), page, pageSize)
	if err != nil {
		return nil, 0, apperrors.WrapDB(err)
	}
	return rows, total, nil
}

// CancelExecution 取消执行（取消当前 ops 任务并落 canceled）。
func (s *Service) CancelExecution(ctx context.Context, operator *model.User, projectID, executionID uint64) (
	*ExecutionView, error,
) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	exec, err := s.loadExecution(ctx, projectID, executionID)
	if err != nil {
		return nil, err
	}
	if isTerminalExecStatus(exec.Status) {
		return s.executionView(ctx, exec)
	}
	if err := s.requestCancellation(ctx, exec); err != nil {
		return nil, err
	}
	targets, err := s.repo.ListExecutionTargets(ctx, exec.ID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	for _, tid := range distinctTaskIDs(targets) {
		if _, err := s.ops.Cancel(ctx, operator, tid); err != nil {
			return nil, err
		}
	}
	if err := s.advance(ctx, exec.ID); err != nil {
		return nil, err
	}
	return s.GetExecution(ctx, operator, projectID, executionID)
}

// ReconcileExecution 对当前步骤的 ops 任务做显式对账（unknown 收敛）。
func (s *Service) ReconcileExecution(ctx context.Context, operator *model.User, projectID, executionID uint64) (
	*ExecutionView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	exec, err := s.loadExecution(ctx, projectID, executionID)
	if err != nil {
		return nil, err
	}
	targets, err := s.repo.ListExecutionTargets(ctx, exec.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list execution targets failed", err)
	}
	for _, tid := range distinctTaskIDs(targets) {
		if _, rerr := s.ops.Reconcile(ctx, operator, tid); rerr != nil {
			return nil, rerr
		}
	}
	if err := s.advance(ctx, exec.ID); err != nil {
		return nil, err
	}
	return s.GetExecution(ctx, operator, projectID, executionID)
}

func distinctTaskIDs(targets []*model.JobExecutionTarget) []uint64 {
	seen := map[uint64]bool{}
	out := make([]uint64, 0, 4)
	for _, t := range targets {
		if t.TaskID == 0 || seen[t.TaskID] {
			continue
		}
		seen[t.TaskID] = true
		out = append(out, t.TaskID)
	}
	return out
}

func isTerminalExecStatus(status string) bool {
	switch status {
	case model.JobExecSucceeded, model.JobExecFailed, model.JobExecPartial, model.JobExecCanceled:
		return true
	}
	return false
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:min(max, len(runes))])
}

// mapOpsTargetState 把 ops target 状态映射到作业目标状态。
func mapOpsTargetState(status, message, resultJSON string) (string, int, string) {
	exitCode := -1
	if strings.TrimSpace(resultJSON) != "" {
		var parsed struct {
			ExitCode *int `json:"exit_code"`
		}
		if json.Unmarshal([]byte(resultJSON), &parsed) == nil && parsed.ExitCode != nil {
			exitCode = *parsed.ExitCode
		}
	}
	msg := strings.TrimSpace(message)
	switch status {
	case model.OpsTargetPending:
		return model.JobTargetPending, exitCode, msg
	case model.OpsTargetSent, model.OpsTargetRunning:
		return model.JobTargetRunning, exitCode, msg
	case model.OpsTargetSuccess:
		if exitCode < 0 {
			exitCode = 0
		}
		if exitCode != 0 {
			return model.JobTargetFailed, exitCode, msg
		}
		return model.JobTargetSucceeded, exitCode, msg
	case model.OpsTargetCanceled:
		return model.JobTargetCanceled, exitCode, msg
	case model.OpsTargetUnknown:
		return model.JobTargetUnknown, exitCode, msg
	case model.OpsTargetFailed, model.OpsTargetTimeout:
		if strings.Contains(msg, "DENIED_BY_") {
			return model.JobTargetDenied, exitCode, msg
		}
		return model.JobTargetFailed, exitCode, msg
	}
	return model.JobTargetPending, exitCode, msg
}

func countTargetStates(targets []*model.JobExecutionTarget) (success, failed, unknown, canceled, running int) {
	for _, t := range targets {
		switch t.State {
		case model.JobTargetSucceeded:
			success++
		case model.JobTargetFailed, model.JobTargetDenied:
			failed++
		case model.JobTargetUnknown:
			unknown++
		case model.JobTargetCanceled:
			canceled++
		case model.JobTargetPending, model.JobTargetRunning:
			running++
		}
	}
	return
}

func stepMessage(targets []*model.JobExecutionTarget) string {
	for _, t := range targets {
		if t.State == model.JobTargetFailed || t.State == model.JobTargetDenied {
			return t.Message
		}
	}
	return ""
}
