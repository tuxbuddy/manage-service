// Package job 作业中心（Job Center）：可版本化脚本、线性 Playbook、目标选择器、
// 执行聚合、危险规则与一次性审批。
//
// 设计要点：
//   - 执行不新造通道：脚本正文落 Artifact CAS 后复用 ops run_artifact 下发；
//     目标扇出、租约、unknown 对账全部复用 Task Domain；
//   - L2+ 动作必须携带一次性审批凭证（approval.ActionJobExecute），凭证绑定
//     (脚本/模板版本, 参数, 目标快照 hash)；
//   - 危险规则 deny 直接拒绝，require_approval 提升到 L3 走凭证。
package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tuxbuddy/manage-service/internal/pkg/cronx"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	artifactsvc "github.com/tuxbuddy/manage-service/internal/app/artifact"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	maxScriptBytes       = 512 * 1024
	maxSteps             = 32
	defaultJobTimeoutSec = 300
	maxJobTimeoutSec     = 7200
)

// interpreter 白名单与 manage-agent run_artifact 的解释器白名单逐字一致。
var allowedInterpreters = map[string]string{
	"bash":    ".sh",
	"sh":      ".sh",
	"python3": ".py",
	"perl":    ".pl",
}

// Service 作业中心领域服务。
type Service struct {
	alerts   scheduleAlerts
	repo     *dao.JobRepository
	agents   *dao.AgentRepository
	ops      *opssvc.Service
	artifact *artifactsvc.Service
	projects *projectsvc.Service
	nowFn    func() time.Time
}

// NewService 构造服务；ops/artifact 传 nil 时自建实例（单测形态）。
func NewService(ops *opssvc.Service, artifact *artifactsvc.Service) *Service {
	if ops == nil {
		ops = opssvc.NewService()
	}
	if artifact == nil {
		artifact = artifactsvc.NewService()
	}
	return &Service{
		repo:     dao.NewJobRepository(),
		agents:   dao.NewAgentRepository(),
		ops:      ops,
		artifact: artifact,
		projects: projectsvc.NewService(),
		nowFn:    time.Now,
	}
}

// ---- 授权与通用工具 ----

func (s *Service) requireProject(ctx context.Context, operator *model.User, projectID uint64) error {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return err
	}
	return nil
}

func (s *Service) requireProjectAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
	return s.projects.RequireAdmin(ctx, operator, projectID)
}

func operatorName(u *model.User) string {
	if u == nil {
		return ""
	}
	if strings.TrimSpace(u.DisplayName) != "" {
		return u.DisplayName
	}
	return u.Username
}

func wrapJobDB(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return apperrors.NotFound("record not found")
	}
	return apperrors.WrapDB(err)
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func normalizeInterpreter(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		v = "bash"
	}
	if _, ok := allowedInterpreters[v]; !ok {
		return "", apperrors.BadRequest("interpreter must be one of bash, sh, python3, perl")
	}
	return v, nil
}

func normalizeTimeout(sec int) (int, error) {
	if sec == 0 {
		return defaultJobTimeoutSec, nil
	}
	if sec < 1 || sec > maxJobTimeoutSec {
		return 0, apperrors.BadRequest(fmt.Sprintf("timeout_sec must be between 1 and %d", maxJobTimeoutSec))
	}
	return sec, nil
}

// ---- 脚本 ----

// ScriptInput 创建脚本 / 发布新版本的入参。
type ScriptInput struct {
	Name              string          `json:"name"`
	Description       string          `json:"description"`
	Interpreter       string          `json:"interpreter"`
	RiskLevel         string          `json:"risk_level"`
	Content           string          `json:"content"`
	ParamSchema       json.RawMessage `json:"param_schema"`
	DefaultTimeoutSec int             `json:"default_timeout_sec"`
}

// ScriptView 脚本详情（含版本列表）。
type ScriptView struct {
	*model.JobScript
	Versions []*model.JobScriptVersion `json:"versions,omitempty"`
	Params   []ParamSpec               `json:"params,omitempty"`
}

func validateScriptInput(in ScriptInput) (ScriptInput, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return in, apperrors.BadRequest("name is required")
	}
	if len(in.Name) > 128 {
		return in, apperrors.BadRequest("name is too long")
	}
	if strings.TrimSpace(in.Content) == "" {
		return in, apperrors.BadRequest("content is required")
	}
	if len(in.Content) > maxScriptBytes {
		return in, apperrors.BadRequest(fmt.Sprintf("content exceeds %d bytes", maxScriptBytes))
	}
	interp, err := normalizeInterpreter(in.Interpreter)
	if err != nil {
		return in, err
	}
	in.Interpreter = interp
	if err := ValidateRiskLevel(in.RiskLevel); err != nil {
		return in, apperrors.BadRequest(err.Error())
	}
	if in.RiskLevel = NormalizeRiskLevel(in.RiskLevel); in.RiskLevel == "" {
		in.RiskLevel = model.JobRiskL0
	}
	if _, err := ParseParamSchema(string(in.ParamSchema)); err != nil {
		return in, apperrors.BadRequest(err.Error())
	}
	timeout, err := normalizeTimeout(in.DefaultTimeoutSec)
	if err != nil {
		return in, err
	}
	in.DefaultTimeoutSec = timeout
	return in, nil
}

// CreateScript 创建脚本并发布 v1。
func (s *Service) CreateScript(ctx context.Context, operator *model.User,
	projectID uint64, in ScriptInput,
) (*ScriptView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	in, err := validateScriptInput(in)
	if err != nil {
		return nil, err
	}
	now := s.nowFn().UTC()
	script := &model.JobScript{
		ProjectID: projectID, Name: in.Name, Description: strings.TrimSpace(in.Description),
		Interpreter: in.Interpreter, RiskLevel: in.RiskLevel, Status: model.JobScriptStatusPublished,
		CreatedBy: operator.ID, CreatedName: operatorName(operator), CreatedAt: now, UpdatedAt: now,
	}
	script.CurrentVersion = 1
	ver := &model.JobScriptVersion{
		ScriptID: script.ID, Version: 1, Content: in.Content,
		ContentHash: sha256Hex([]byte(in.Content)), ParamSchemaJSON: string(in.ParamSchema),
		DefaultTimeoutSec: in.DefaultTimeoutSec, PublishedAt: now, Interpreter: in.Interpreter, RiskLevel: in.RiskLevel,
	}
	if err := s.repo.PublishScript(ctx, script, ver, nil); err != nil {
		return nil, wrapJobDB(err)
	}
	return s.GetScript(ctx, operator, projectID, script.ID)
}

// PublishScriptVersion 发布脚本新版本（内容、schema、超时）。
func (s *Service) PublishScriptVersion(ctx context.Context, operator *model.User,
	projectID, scriptID uint64, in ScriptInput,
) (*ScriptView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	script, err := s.loadScript(ctx, projectID, scriptID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Name) == "" {
		in.Name = script.Name
	}
	if strings.TrimSpace(in.Interpreter) == "" {
		in.Interpreter = script.Interpreter
	}
	if strings.TrimSpace(in.RiskLevel) == "" {
		in.RiskLevel = script.RiskLevel
	}
	in, err = validateScriptInput(in)
	if err != nil {
		return nil, err
	}
	versions, err := s.repo.ListScriptVersions(ctx, script.ID)
	if err != nil {
		return nil, wrapJobDB(err)
	}
	next := 1
	if len(versions) > 0 {
		next = versions[0].Version + 1
	}
	now := s.nowFn().UTC()
	ver := &model.JobScriptVersion{
		ScriptID: script.ID, Version: next, Content: in.Content,
		ContentHash: sha256Hex([]byte(in.Content)), ParamSchemaJSON: string(in.ParamSchema),
		DefaultTimeoutSec: in.DefaultTimeoutSec, PublishedAt: now, Interpreter: in.Interpreter, RiskLevel: in.RiskLevel,
	}
	fields := map[string]any{
		"current_version": next, "updated_at": now,
		"interpreter": in.Interpreter, "risk_level": in.RiskLevel,
		"status": model.JobScriptStatusPublished,
	}
	if strings.TrimSpace(in.Description) != "" {
		fields["description"] = strings.TrimSpace(in.Description)
	}
	if err := s.repo.PublishScript(ctx, script, ver, fields); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update job script failed", err)
	}
	return s.GetScript(ctx, operator, projectID, script.ID)
}

// UpdateScriptMeta 修改脚本元信息（名称、描述、风险等级）。
func (s *Service) UpdateScriptMeta(ctx context.Context, operator *model.User,
	projectID, scriptID uint64, name, description, riskLevel *string,
) (*ScriptView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if _, err := s.loadScript(ctx, projectID, scriptID); err != nil {
		return nil, err
	}
	fields := map[string]any{"updated_at": s.nowFn().UTC()}
	if name != nil && strings.TrimSpace(*name) != "" {
		fields["name"] = strings.TrimSpace(*name)
	}
	if description != nil {
		fields["description"] = strings.TrimSpace(*description)
	}
	if riskLevel != nil && strings.TrimSpace(*riskLevel) != "" {
		if err := ValidateRiskLevel(*riskLevel); err != nil {
			return nil, apperrors.BadRequest(err.Error())
		}
		fields["risk_level"] = NormalizeRiskLevel(*riskLevel)
	}
	if err := s.repo.UpdateScript(ctx, scriptID, fields); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update job script failed", err)
	}
	return s.GetScript(ctx, operator, projectID, scriptID)
}

func (s *Service) loadScript(ctx context.Context, projectID, scriptID uint64) (*model.JobScript, error) {
	script, err := s.repo.GetScript(ctx, scriptID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("job script not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load job script failed", err)
	}
	if script.ProjectID != projectID {
		return nil, apperrors.Forbidden("job script does not belong to this project")
	}
	return script, nil
}

// ListScripts 项目脚本列表。
func (s *Service) ListScripts(ctx context.Context, operator *model.User, projectID uint64,
	keyword, status string, page, pageSize int,
) ([]*model.JobScript, int64, error) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, 0, err
	}
	rows, total, err := s.repo.ListScripts(ctx, projectID, strings.TrimSpace(keyword),
		strings.TrimSpace(status), page, pageSize)
	if err != nil {
		return nil, 0, apperrors.WrapDB(err)
	}
	return rows, total, nil
}

// GetScript 脚本详情（含版本与参数声明）。
func (s *Service) GetScript(ctx context.Context, operator *model.User, projectID, scriptID uint64) (*ScriptView, error) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, err
	}
	script, err := s.loadScript(ctx, projectID, scriptID)
	if err != nil {
		return nil, err
	}
	versions, err := s.repo.ListScriptVersions(ctx, script.ID)
	if err != nil {
		return nil, wrapJobDB(err)
	}
	view := &ScriptView{JobScript: script, Versions: versions}
	if len(versions) > 0 {
		if specs, perr := ParseParamSchema(versions[0].ParamSchemaJSON); perr == nil {
			view.Params = specs
		}
	}
	return view, nil
}

// RenderResult 脚本渲染预演结果（不执行）。
type RenderResult struct {
	ScriptID    uint64            `json:"script_id"`
	Version     int               `json:"version"`
	Interpreter string            `json:"interpreter"`
	Env         map[string]string `json:"env"`
	TimeoutSec  int               `json:"timeout_sec"`
	Risk        RiskAssessment    `json:"risk"`
	ContentHash string            `json:"content_hash"`
}

// RenderScript 参数校验与渲染预演。
func (s *Service) RenderScript(ctx context.Context, operator *model.User, projectID, scriptID uint64,
	version int, params map[string]any,
) (*RenderResult, error) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, err
	}
	script, err := s.loadScript(ctx, projectID, scriptID)
	if err != nil {
		return nil, err
	}
	if version <= 0 {
		version = script.CurrentVersion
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
	env, err := RenderParams(specs, params)
	if err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	rules, err := s.repo.ListDangerRules(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load danger rules failed", err)
	}
	return &RenderResult{
		ScriptID: script.ID, Version: ver.Version, Interpreter: ver.Interpreter,
		Env: env, TimeoutSec: ver.DefaultTimeoutSec,
		Risk: classifyVersion(ver, env, script.RiskLevel, rules), ContentHash: ver.ContentHash,
	}, nil
}

// ---- Playbook ----

// StepInput Playbook 步骤入参。
//
// script / check 步骤引用已发布脚本；file 步骤留作后续（需要 artifact 分发动作）。
// Params 是步骤级静态参数模板，执行时按脚本参数 schema 校验后渲染为环境变量。
type StepInput struct {
	Name            string         `json:"name"`
	StepType        string         `json:"step_type"`
	ScriptID        uint64         `json:"script_id"`
	ScriptVersion   int            `json:"script_version"`
	ArtifactID      uint64         `json:"artifact_id"`
	Params          map[string]any `json:"params"`
	TargetPath      string         `json:"target_path"`
	TimeoutSec      int            `json:"timeout_sec"`
	ContinueOnError bool           `json:"continue_on_error"`
}

// PlaybookInput 创建 Playbook / 发布新版本入参。
type PlaybookInput struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	RiskLevel   string      `json:"risk_level"`
	Steps       []StepInput `json:"steps"`
}

// PlaybookView Playbook 详情。
type PlaybookView struct {
	// Template parameters are only sent to administrators who can publish a revision.
	StepParams map[uint64]json.RawMessage `json:"step_params,omitempty"`
	*model.JobPlaybook
	Version *model.JobPlaybookVersion `json:"version,omitempty"`
	Steps   []*model.JobPlaybookStep  `json:"steps,omitempty"`
}

// mergeStepParams 用执行级参数覆盖步骤模板里同名参数（仅限脚本 schema 声明的参数）。
// used 记录被命中的执行参数名（用于拒绝未声明的执行参数）。
func mergeStepParams(specs []ParamSpec, stepParams, execParams map[string]any, used map[string]bool) map[string]any {
	if len(execParams) == 0 {
		return stepParams
	}
	declared := make(map[string]bool, len(specs))
	for _, sp := range specs {
		declared[sp.Name] = true
	}
	out := make(map[string]any, len(stepParams)+len(execParams))
	for k, v := range stepParams {
		out[k] = v
	}
	for k, v := range execParams {
		if declared[k] {
			out[k] = v
			if used != nil {
				used[k] = true
			}
		}
	}
	return out
}

func (s *Service) validatePlaybookSteps(ctx context.Context, projectID uint64, steps []StepInput,
	rules []*model.JobDangerRule,
) (string, []*model.JobPlaybookStep, error) {
	if len(steps) == 0 {
		return "", nil, apperrors.BadRequest("steps is required")
	}
	if len(steps) > maxSteps {
		return "", nil, apperrors.BadRequest(fmt.Sprintf("at most %d steps per playbook", maxSteps))
	}
	maxRisk := model.JobRiskL0
	rows := make([]*model.JobPlaybookStep, 0, len(steps))
	for i, step := range steps {
		if step.TimeoutSec < 0 || step.TimeoutSec > maxJobTimeoutSec {
			return "", nil, apperrors.BadRequest("invalid step timeout")
		}
		stepName := strings.TrimSpace(step.Name)
		if stepName == "" {
			stepName = fmt.Sprintf("step-%d", i+1)
		}
		st := strings.ToLower(strings.TrimSpace(step.StepType))
		if st == "" {
			st = model.JobStepScript
		}
		if st == model.JobStepFile {
			if step.ArtifactID == 0 {
				return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: artifact_id is required for file step", i+1))
			}
			target := strings.TrimSpace(step.TargetPath)
			if target == "" || !strings.HasPrefix(target, "/") || path.Clean(target) != target || target == "/" || strings.ContainsAny(target, "\x00\n\r") || len(target) > 500 {
				return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: target_path must be an absolute path without ..", i+1))
			}
			if art, aerr := dao.NewArtifactRepository().GetByID(ctx, step.ArtifactID); aerr != nil || art.ProjectID != projectID || art.Source == "agent" || len(art.SHA256) != 64 {
				return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: artifact %d not found", i+1, step.ArtifactID))
			}
			// 文件写入属于变更类动作：至少 L2（需要审批）。
			fileRisk := ClassifyRisk(target, nil, model.JobRiskL2, rules)
			if fileRisk.Blocked {
				return "", nil, apperrors.Forbidden(blockedMessage(fileRisk))
			}
			if RiskRank(fileRisk.Level) > RiskRank(maxRisk) {
				maxRisk = fileRisk.Level
			}
			rows = append(rows, &model.JobPlaybookStep{
				Ordinal: i + 1, Name: stepName, StepType: st, ArtifactID: step.ArtifactID,
				ParamsTemplateJSON: "{}", TargetPath: target, TimeoutSec: step.TimeoutSec,
				ContinueOnError: step.ContinueOnError,
			})
			continue
		}
		if st != model.JobStepScript && st != model.JobStepCheck {
			return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: unsupported step_type %q (script|check|file)", i+1, st))
		}
		if step.ScriptID == 0 {
			return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: script_id is required", i+1))
		}
		script, err := s.loadScript(ctx, projectID, step.ScriptID)
		if err != nil {
			return "", nil, err
		}
		if script.Status != model.JobScriptStatusPublished {
			return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: script %d is not published", i+1, script.ID))
		}
		verNum := step.ScriptVersion
		if verNum <= 0 {
			verNum = script.CurrentVersion
		}
		ver, err := s.repo.GetScriptVersion(ctx, script.ID, verNum)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: script %d version %d not found", i+1, script.ID, verNum))
			}
			return "", nil, apperrors.Wrap(apperrors.CodeDBError, "load script version failed", err)
		}
		specs, err := ParseParamSchema(ver.ParamSchemaJSON)
		if err != nil {
			return "", nil, apperrors.BadRequest(err.Error())
		}
		if step.Params == nil {
			step.Params = map[string]any{}
		}
		env, err := RenderParams(specs, step.Params)
		if err != nil {
			return "", nil, apperrors.BadRequest(fmt.Sprintf("step %d: %v", i+1, err))
		}
		assess := classifyVersion(ver, env, script.RiskLevel, rules)
		if RiskRank(assess.Level) > RiskRank(maxRisk) {
			maxRisk = assess.Level
		}
		paramsJSON, _ := json.Marshal(step.Params)
		rows = append(rows, &model.JobPlaybookStep{
			Ordinal: i + 1, Name: stepName, StepType: st, ScriptID: script.ID, ScriptVersion: ver.Version,
			ArtifactID: step.ArtifactID, ParamsTemplateJSON: string(paramsJSON), TargetPath: step.TargetPath,
			TimeoutSec: step.TimeoutSec, ContinueOnError: step.ContinueOnError,
		})
	}
	return maxRisk, rows, nil
}

// CreatePlaybook 创建 Playbook 并发布 v1。
func (s *Service) CreatePlaybook(ctx context.Context, operator *model.User,
	projectID uint64, in PlaybookInput,
) (*PlaybookView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	if err := ValidateRiskLevel(in.RiskLevel); err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	rules, err := s.repo.ListDangerRules(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load danger rules failed", err)
	}
	maxRisk, stepRows, err := s.validatePlaybookSteps(ctx, projectID, in.Steps, rules)
	if err != nil {
		return nil, err
	}
	if RiskRank(NormalizeRiskLevel(in.RiskLevel)) > RiskRank(maxRisk) {
		maxRisk = NormalizeRiskLevel(in.RiskLevel)
	}
	now := s.nowFn().UTC()
	pb := &model.JobPlaybook{
		ProjectID: projectID, Name: name, Description: strings.TrimSpace(in.Description),
		RiskLevel: maxRisk, Status: model.JobScriptStatusPublished, CurrentVersion: 1,
		CreatedBy: operator.ID, CreatedName: operatorName(operator), CreatedAt: now, UpdatedAt: now,
	}
	ver := &model.JobPlaybookVersion{Version: 1, Description: pb.Description, ContentHash: playbookHash(stepRows), PublishedAt: now}
	if err := s.repo.PublishPlaybook(ctx, pb, ver, stepRows, nil); err != nil {
		return nil, wrapJobDB(err)
	}
	return s.GetPlaybook(ctx, operator, projectID, pb.ID)
}

// PublishPlaybookVersion 发布 Playbook 新版本。
func (s *Service) PublishPlaybookVersion(ctx context.Context, operator *model.User,
	projectID, playbookID uint64, in PlaybookInput,
) (*PlaybookView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	pb, err := s.loadPlaybook(ctx, projectID, playbookID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Name) == "" {
		in.Name = pb.Name
	}
	if err := ValidateRiskLevel(in.RiskLevel); err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	rules, err := s.repo.ListDangerRules(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load danger rules failed", err)
	}
	maxRisk, stepRows, err := s.validatePlaybookSteps(ctx, projectID, in.Steps, rules)
	if err != nil {
		return nil, err
	}
	if RiskRank(NormalizeRiskLevel(in.RiskLevel)) > RiskRank(maxRisk) {
		maxRisk = NormalizeRiskLevel(in.RiskLevel)
	}
	next := pb.CurrentVersion + 1
	now := s.nowFn().UTC()
	ver := &model.JobPlaybookVersion{Version: next, Description: strings.TrimSpace(in.Description), ContentHash: playbookHash(stepRows), PublishedAt: now}
	if err := s.repo.PublishPlaybook(ctx, pb, ver, stepRows, map[string]any{"current_version": next, "risk_level": maxRisk, "updated_at": now, "description": ver.Description}); err != nil {
		return nil, wrapJobDB(err)
	}
	return s.GetPlaybook(ctx, operator, projectID, pb.ID)
}

func (s *Service) loadPlaybook(ctx context.Context, projectID, playbookID uint64) (*model.JobPlaybook, error) {
	pb, err := s.repo.GetPlaybook(ctx, playbookID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("job playbook not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load job playbook failed", err)
	}
	if pb.ProjectID != projectID {
		return nil, apperrors.Forbidden("job playbook does not belong to this project")
	}
	return pb, nil
}

// ValidatePlaybook 校验 Playbook 入参（不落库），返回计算出的整体风险等级。
func (s *Service) ValidatePlaybook(ctx context.Context, operator *model.User, projectID uint64,
	in PlaybookInput,
) (string, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return "", err
	}
	rules, err := s.repo.ListDangerRules(ctx, projectID)
	if err != nil {
		return "", apperrors.Wrap(apperrors.CodeDBError, "load danger rules failed", err)
	}
	maxRisk, _, err := s.validatePlaybookSteps(ctx, projectID, in.Steps, rules)
	if err != nil {
		return "", err
	}
	return maxRisk, nil
}

// ListPlaybooks 项目 Playbook 列表。
func (s *Service) ListPlaybooks(ctx context.Context, operator *model.User, projectID uint64,
	keyword string, page, pageSize int,
) ([]*model.JobPlaybook, int64, error) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, 0, err
	}
	rows, total, err := s.repo.ListPlaybooks(ctx, projectID, strings.TrimSpace(keyword), page, pageSize)
	if err != nil {
		return nil, 0, apperrors.WrapDB(err)
	}
	return rows, total, nil
}

// GetPlaybook Playbook 详情（含版本与步骤）。
func (s *Service) GetPlaybook(ctx context.Context, operator *model.User, projectID, playbookID uint64) (*PlaybookView, error) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, err
	}
	pb, err := s.loadPlaybook(ctx, projectID, playbookID)
	if err != nil {
		return nil, err
	}
	view := &PlaybookView{JobPlaybook: pb}
	if pb.CurrentVersion > 0 {
		ver, err := s.repo.GetPlaybookVersion(ctx, pb.ID, pb.CurrentVersion)
		if err != nil {
			return nil, wrapJobDB(err)
		}
		view.Version = ver
		steps, err := s.repo.ListPlaybookSteps(ctx, ver.ID)
		if err != nil {
			return nil, wrapJobDB(err)
		}
		view.Steps = steps
		if s.requireProjectAdmin(ctx, operator, projectID) == nil {
			view.StepParams = make(map[uint64]json.RawMessage, len(steps))
			for _, step := range steps {
				if step.ParamsTemplateJSON != "" && step.ParamsTemplateJSON != "null" {
					if !json.Valid([]byte(step.ParamsTemplateJSON)) {
						return nil, apperrors.Conflict("invalid step parameters")
					}
					view.StepParams[step.ID] = json.RawMessage(step.ParamsTemplateJSON)
				} else {
					view.StepParams[step.ID] = json.RawMessage("{}")
				}
			}
		}
	}
	return view, nil
}

// ---- 目标选择器 ----

// TargetSelector 预览允许空筛选，执行全项目必须明确设置 all。
type TargetSelector struct {
	All            bool     `json:"all"`
	AgentIDs       []uint64 `json:"agent_ids"`
	ClusterIDs     []uint64 `json:"cluster_ids"`
	OSFamily       string   `json:"os_family"`
	Arch           string   `json:"arch"`
	ExcludeOffline bool     `json:"exclude_offline"`
}

// TargetInfo 单个命中目标。
type TargetInfo struct {
	Capabilities model.WorkflowCapabilities `json:"capabilities"`
	ClusterID    uint64                     `json:"cluster_id"`
	AgentID      uint64                     `json:"agent_id"`
	ResourceID   string                     `json:"resource_id"`
	Hostname     string                     `json:"hostname"`
	IP           string                     `json:"ip"`
	OSFamily     string                     `json:"os_family"`
	Arch         string                     `json:"arch"`
	Status       string                     `json:"status"`
	Online       bool                       `json:"online"`
}

// TargetPreview 目标预览。
type TargetPreview struct {
	Total       int          `json:"total"`
	Online      int          `json:"online"`
	Offline     int          `json:"offline"`
	FilteredOut int          `json:"filtered_out"`
	Targets     []TargetInfo `json:"targets"`
}

func (s *Service) offlineThreshold() time.Duration {
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.OfflineThresholdSec > 0 {
		return time.Duration(conf.GlobalConfig.Agent.OfflineThresholdSec) * time.Second
	}
	return 180 * time.Second
}

func (s *Service) resolveTargets(ctx context.Context, operator *model.User, projectID uint64,
	selector TargetSelector,
) ([]TargetInfo, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list agents failed", err)
	}
	byID := make(map[uint64]*model.Agent, len(agents))
	for _, a := range agents {
		byID[a.ID] = a
	}
	if len(selector.AgentIDs) > 0 {
		for _, id := range selector.AgentIDs {
			if _, ok := byID[id]; !ok {
				return nil, apperrors.Forbidden(fmt.Sprintf("agent %d is not in project %d", id, projectID))
			}
		}
	}
	wanted := make(map[uint64]bool, len(selector.AgentIDs))
	for _, id := range selector.AgentIDs {
		wanted[id] = true
	}
	clusterSet := make(map[uint64]bool, len(selector.ClusterIDs))
	for _, id := range selector.ClusterIDs {
		clusterSet[id] = true
	}
	now := s.nowFn().UTC()
	threshold := s.offlineThreshold()
	out := make([]TargetInfo, 0, len(agents))
	for _, a := range agents {
		if len(wanted) > 0 && !wanted[a.ID] {
			continue
		}
		if len(clusterSet) > 0 && !clusterSet[a.ClusterID] {
			continue
		}
		if selector.OSFamily != "" && !strings.EqualFold(a.OSFamily, selector.OSFamily) {
			continue
		}
		if selector.Arch != "" && !strings.EqualFold(a.Arch, selector.Arch) {
			continue
		}
		online := a.Status == model.AgentStatusAllowed && now.Sub(a.LastSeenAt) <= threshold
		if selector.ExcludeOffline && !online {
			continue
		}
		out = append(out, TargetInfo{Capabilities: a.Workflows(), AgentID: a.ID, ClusterID: a.ClusterID, ResourceID: a.AgentUUID,
			Hostname: a.Hostname, IP: a.IP, OSFamily: a.OSFamily, Arch: a.Arch,
			Status: a.Status, Online: online})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
}

// PreviewTargets 目标选择器预览（不落库）。
func (s *Service) PreviewTargets(ctx context.Context, operator *model.User, projectID uint64,
	selector TargetSelector,
) (*TargetPreview, error) {
	targets, err := s.resolveTargets(ctx, operator, projectID, selector)
	if err != nil {
		return nil, err
	}
	preview := &TargetPreview{Total: len(targets), Targets: targets}
	for _, t := range targets {
		if t.Online {
			preview.Online++
		} else {
			preview.Offline++
		}
	}
	return preview, nil
}

func targetHash(targets []TargetInfo) string {
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, fmt.Sprintf("%d/%d/%x", t.AgentID, t.ClusterID, []byte(t.ResourceID)))
	}
	return sha256Hex([]byte(strings.Join(ids, ",")))
}

// ---- 命名选择器 CRUD ----

// SelectorInput 创建命名选择器入参。
type SelectorInput struct {
	Name     string         `json:"name"`
	Selector TargetSelector `json:"selector"`
}

func (s *Service) CreateSelector(ctx context.Context, operator *model.User, projectID uint64,
	in SelectorInput,
) (*model.JobTargetSelector, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	if !explicit(in.Selector) {
		return nil, apperrors.BadRequest("select targets or set all explicitly")
	}
	preview, err := s.PreviewTargets(ctx, operator, projectID, in.Selector)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(in.Selector)
	now := s.nowFn().UTC()
	row := &model.JobTargetSelector{ProjectID: projectID, Name: strings.TrimSpace(in.Name),
		SelectorJSON: string(raw), LastResolvedCount: preview.Total, CreatedAt: now, UpdatedAt: now}
	if err := s.repo.CreateSelector(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create selector failed", err)
	}
	return row, nil
}

func (s *Service) ListSelectors(ctx context.Context, operator *model.User, projectID uint64) (
	[]*model.JobTargetSelector, error,
) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListSelectors(ctx, projectID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return rows, nil
}

func (s *Service) DeleteSelector(ctx context.Context, operator *model.User, projectID, selectorID uint64) error {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	if err := s.repo.DeleteSelector(ctx, projectID, selectorID); err != nil {
		return wrapJobDB(err)
	}
	return nil
}

// ---- 调度 ----

// ScheduleInput 创建 / 更新调度入参。
type ScheduleInput struct {
	Notify            bool   `json:"notify"`
	Name              string `json:"name"`
	PlaybookID        uint64 `json:"playbook_id"`
	PlaybookVersion   int    `json:"playbook_version"`
	TargetSelectorID  uint64 `json:"target_selector_id"`
	Cron              string `json:"cron"`
	Timezone          string `json:"timezone"`
	Enabled           *bool  `json:"enabled"`
	ConcurrencyPolicy string `json:"concurrency_policy"`
	WindowStart       string `json:"window_start"`
	WindowEnd         string `json:"window_end"`
}

func (s *Service) CreateSchedule(ctx context.Context, operator *model.User, projectID uint64,
	in ScheduleInput,
) (*model.JobSchedule, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Cron) == "" {
		return nil, apperrors.BadRequest("cron is required")
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	pb, err := s.loadPlaybook(ctx, projectID, in.PlaybookID)
	if err != nil {
		return nil, err
	}
	if in.PlaybookVersion == 0 {
		in.PlaybookVersion = pb.CurrentVersion
	}
	if _, err = s.repo.GetPlaybookVersion(ctx, pb.ID, in.PlaybookVersion); err != nil {
		return nil, apperrors.BadRequest("invalid playbook version")
	}
	if spec, err := cronx.Parse(in.Cron); err != nil || spec.Next(s.nowFn().UTC()).IsZero() {
		return nil, apperrors.BadRequest("invalid cron")
	}
	if err = validateWindow(in.WindowStart, in.WindowEnd); err != nil {
		return nil, err
	}
	if in.TargetSelectorID == 0 {
		return nil, apperrors.BadRequest("target_selector_id is required")
	}
	sel, err := s.repo.GetSelector(ctx, in.TargetSelectorID)
	if err != nil || sel.ProjectID != projectID {
		return nil, apperrors.BadRequest("target selector not found in this project")
	}
	policy := strings.ToLower(strings.TrimSpace(in.ConcurrencyPolicy))
	if policy == "" {
		policy = model.JobConcurrencySkip
	}
	switch policy {
	case model.JobConcurrencySkip, model.JobConcurrencyQueue, model.JobConcurrencyCancelRunning:
	default:
		return nil, apperrors.BadRequest("concurrency_policy must be skip, queue or cancel_running")
	}
	tz := strings.TrimSpace(in.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil || tz == "Local" || len(tz) > 64 {
		return nil, apperrors.BadRequest("invalid cron timezone")
	}
	enabled := false
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	now := s.nowFn().UTC()
	row := &model.JobSchedule{Notify: in.Notify, ProjectID: projectID, Name: strings.TrimSpace(in.Name),
		PlaybookID: in.PlaybookID, PlaybookVersion: in.PlaybookVersion,
		TargetSelectorID: in.TargetSelectorID, Cron: strings.TrimSpace(in.Cron), Timezone: tz,
		Enabled: enabled, ConcurrencyPolicy: policy, WindowStart: strings.TrimSpace(in.WindowStart),
		WindowEnd: strings.TrimSpace(in.WindowEnd), CreatedBy: operator.ID,
		CreatedName: operatorName(operator), CreatedAt: now, UpdatedAt: now}
	if err := s.repo.CreateSchedule(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create schedule failed", err)
	}
	return row, nil
}

func (s *Service) ListSchedules(ctx context.Context, operator *model.User, projectID uint64) ([]*model.JobSchedule, error) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListSchedules(ctx, projectID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return rows, nil
}

func (s *Service) SetScheduleEnabled(ctx context.Context, operator *model.User, projectID, scheduleID uint64,
	enabled bool,
) (*model.JobSchedule, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	row, err := s.repo.GetSchedule(ctx, scheduleID)
	if err != nil || row.ProjectID != projectID {
		return nil, apperrors.NotFound("job schedule not found")
	}
	if err := s.repo.UpdateSchedule(ctx, scheduleID, map[string]any{
		"enabled": enabled, "updated_at": s.nowFn().UTC(),
	}); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update schedule failed", err)
	}
	row.Enabled = enabled
	return row, nil
}

func (s *Service) DeleteSchedule(ctx context.Context, operator *model.User, projectID, scheduleID uint64) error {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	if err := s.repo.DeleteSchedule(ctx, projectID, scheduleID); err != nil {
		return wrapJobDB(err)
	}
	return nil
}

// ---- 危险规则 ----

// DangerRuleInput 创建自定义危险规则入参。
type DangerRuleInput struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Pattern string `json:"pattern"`
	Level   string `json:"level"`
	Action  string `json:"action"`
}

// DangerRuleView 规则视图（内置 + 自定义）。
type DangerRuleView struct {
	ID      uint64 `json:"id,omitempty"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Pattern string `json:"pattern"`
	Level   string `json:"level"`
	Action  string `json:"action"`
	Enabled bool   `json:"enabled"`
	Builtin bool   `json:"builtin"`
}

func (s *Service) ListDangerRules(ctx context.Context, operator *model.User, projectID uint64) (
	[]DangerRuleView, error,
) {
	if err := s.requireProject(ctx, operator, projectID); err != nil {
		return nil, err
	}
	out := make([]DangerRuleView, 0, len(builtinDangerRules)+4)
	for _, b := range builtinDangerRules {
		out = append(out, DangerRuleView{Name: b.Name, Kind: b.Kind, Pattern: b.Pattern,
			Level: b.Level, Action: b.Action, Enabled: true, Builtin: true})
	}
	custom, err := s.repo.ListDangerRules(ctx, projectID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	for _, r := range custom {
		out = append(out, DangerRuleView{ID: r.ID, Name: r.Name, Kind: r.Kind, Pattern: r.Pattern,
			Level: r.Level, Action: r.Action, Enabled: r.Enabled, Builtin: false})
	}
	return out, nil
}

func (s *Service) CreateDangerRule(ctx context.Context, operator *model.User, projectID uint64,
	in DangerRuleInput,
) (*model.JobDangerRule, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	pattern := strings.TrimSpace(in.Pattern)
	if name == "" || pattern == "" {
		return nil, apperrors.BadRequest("name and pattern are required")
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = model.JobRuleKindRegex
	}
	switch kind {
	case model.JobRuleKindCommand, model.JobRuleKindPath, model.JobRuleKindRegex:
	default:
		return nil, apperrors.BadRequest("kind must be command, path or regex")
	}
	if kind != model.JobRuleKindPath {
		if _, err := regexp.Compile(pattern); err != nil {
			return nil, apperrors.BadRequest("invalid regex pattern: " + err.Error())
		}
	}
	level := NormalizeRiskLevel(in.Level)
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = model.JobRuleActionRequireApproval
	}
	if action != model.JobRuleActionDeny && action != model.JobRuleActionRequireApproval {
		return nil, apperrors.BadRequest("action must be deny or require_approval")
	}
	row := &model.JobDangerRule{ProjectID: projectID, Name: name, Kind: kind, Pattern: pattern,
		Level: level, Action: action, Enabled: true, CreatedBy: operator.ID, CreatedAt: s.nowFn().UTC()}
	if err := s.repo.CreateDangerRule(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create danger rule failed", err)
	}
	return row, nil
}

func (s *Service) DeleteDangerRule(ctx context.Context, operator *model.User, projectID, ruleID uint64) error {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	if err := s.repo.DeleteDangerRule(ctx, projectID, ruleID); err != nil {
		return wrapJobDB(err)
	}
	return nil
}

// ---- 审批签发 ----

// ApprovalGrantInput 作业审批签发入参（与创建执行同构）。
type ApprovalGrantInput struct {
	ExpectedHash string          `json:"expected_hash,omitempty"`
	Policy       model.JobPolicy `json:"policy"`
	RetryOf      uint64          `json:"retry_of,omitempty"`
	JobType      string          `json:"job_type"`
	ScriptID     uint64          `json:"script_id"`
	PlaybookID   uint64          `json:"playbook_id"`
	Version      int             `json:"version"`
	Params       map[string]any  `json:"params"`
	Selector     TargetSelector  `json:"selector"`
}

// GrantApproval 签发 job.execute 一次性审批凭证（项目管理员）。
func (s *Service) GrantApproval(ctx context.Context, operator *model.User, projectID uint64,
	in ApprovalGrantInput,
) (*approval.Credential, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	fresh, err := s.activeAdmin(ctx, projectID, operator.ID)
	if err != nil {
		return nil, err
	}
	operator = fresh
	if in.RetryOf != 0 {
		prev, err := s.retryInput(ctx, projectID, in.RetryOf)
		if err != nil {
			return nil, err
		}
		in.JobType, in.ScriptID, in.PlaybookID, in.Version, in.Params, in.Selector, in.Policy = prev.JobType, prev.ScriptID, prev.PlaybookID, prev.Version, prev.Params, prev.Selector, prev.Policy
	}
	plan, err := s.prepareExecution(ctx, operator, projectID, ExecutionInput{
		JobType: in.JobType, ScriptID: in.ScriptID, PlaybookID: in.PlaybookID,
		Version: in.Version, Params: in.Params, Selector: in.Selector, Policy: in.Policy, RetryOf: in.RetryOf, ExpectedHash: in.ExpectedHash,
	})
	if err != nil {
		return nil, err
	}
	if plan.Risk.Blocked {
		return nil, apperrors.Forbidden(blockedMessage(plan.Risk))
	}
	if plan.Risk.Level == model.JobRiskL3 && !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("L3 approval requires a global administrator")
	}
	if !plan.Risk.RequiresApproval {
		return nil, apperrors.BadRequest("this job risk level does not require an approval credential")
	}
	cred, err := approval.Grant(ctx, approval.GrantInput{
		Action: approval.ActionJobExecute, ProjectID: projectID, AgentID: 0,
		Template: plan.Template, DurationSec: 0, Params: plan.Binding,
		RiskLevel: plan.Risk.Level, GrantedByID: operator.ID, GrantedByName: operatorName(operator),
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "grant approval credential failed", err)
	}
	return cred, nil
}

func blockedMessage(risk RiskAssessment) string {
	names := make([]string, 0, len(risk.Matches))
	for _, m := range risk.Matches {
		if m.Action == model.JobRuleActionDeny {
			names = append(names, m.Rule)
		}
	}
	if len(names) == 0 {
		return "job blocked by danger rule"
	}
	return "job blocked by danger rule: " + strings.Join(names, ", ")
}

func playbookHash(steps []*model.JobPlaybookStep) string {
	// Explicitly include the template parameters (hidden from ordinary JSON views).
	type boundStep struct {
		Step   *model.JobPlaybookStep `json:"step"`
		Params string                 `json:"params"`
	}
	list := make([]boundStep, 0, len(steps))
	for _, st := range steps {
		list = append(list, boundStep{Step: st, Params: st.ParamsTemplateJSON})
	}
	b, _ := json.Marshal(list)
	return sha256Hex(b)
}
