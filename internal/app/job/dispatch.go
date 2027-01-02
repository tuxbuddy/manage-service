package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type jobMaterial struct {
	Script  *model.JobScript
	Version *model.JobScriptVersion
	File    *model.Artifact
	Path    string
}

var errStaleWave = errors.New("job changed during dispatch")

func explicit(sel TargetSelector) bool {
	return sel.All || len(sel.AgentIDs) > 0 || len(sel.ClusterIDs) > 0 || strings.TrimSpace(sel.OSFamily) != "" || strings.TrimSpace(sel.Arch) != ""
}

func normalizePolicy(p model.JobPolicy) (model.JobPolicy, error) {
	if p.BatchSize < 0 || p.BatchSize > 500 || p.Concurrency < 0 || p.Concurrency > 500 || p.MaxFailures < 0 || p.MaxFailures > 5000 || p.FailurePercent < 0 || p.FailurePercent > 100 {
		return p, apperrors.BadRequest("invalid batch size, concurrency or failure limit")
	}
	if p.BatchSize == 0 {
		p.BatchSize = 10
	}
	if p.Concurrency == 0 {
		p.Concurrency = p.BatchSize
	}
	return p, nil
}

func (s *Service) activeAdmin(ctx context.Context, project, id uint64) (*model.User, error) {
	u, err := dao.NewUserRepository().GetByID(ctx, id)
	if err != nil || u.Status != model.UserStatusActive {
		return nil, apperrors.Forbidden("inactive job operator")
	}
	if err := s.requireProjectAdmin(ctx, u, project); err != nil {
		return nil, err
	}
	return u, nil
}

// Rebuild from the immutable version and frozen agent list, not a live selector.
// The creator and, where applicable, the reviewer must still have access.
func (s *Service) resumePlan(ctx context.Context, e *model.JobExecution, rows []*model.JobExecutionTarget) (*model.User, *preparedExecution, error) {
	owner, err := s.activeAdmin(ctx, e.ProjectID, e.OperatorID)
	if err != nil {
		return nil, nil, err
	}
	if e.DispatchBefore != nil && !s.nowFn().UTC().Before(*e.DispatchBefore) {
		return nil, nil, apperrors.Forbidden("dispatch window closed")
	}
	in := ExecutionInput{JobType: e.JobType, Version: e.RefVersion, Policy: e.Policy, RetryOf: e.RetryOf}
	if e.JobType == model.JobTypeScript {
		in.ScriptID = e.RefID
	} else {
		in.PlaybookID = e.RefID
	}
	if err := json.Unmarshal([]byte(e.ParamsJSON), &in.Params); err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		in.Selector.AgentIDs = append(in.Selector.AgentIDs, r.AgentID)
	}
	// The retry was claimed atomically at creation. Keep its reference in the binding.
	in.attempt = e.Attempt
	plan, err := s.prepareExecution(ctx, owner, e.ProjectID, in)
	if err != nil {
		return nil, nil, err
	}
	if plan.TargetHash != e.TargetHash || sha256Hex(plan.Binding) != e.BindingHash {
		return nil, nil, apperrors.Forbidden("job definition, identity or risk changed; approval invalid")
	}
	if plan.Risk.RequiresApproval {
		approved, err := approval.ParamsHash(0, plan.Binding)
		if err != nil || e.ApprovalID == 0 || approved != e.ApprovalHash {
			return nil, nil, apperrors.Forbidden("approval mismatch")
		}
		reviewer, err := s.activeAdmin(ctx, e.ProjectID, e.ReviewerID)
		if err != nil || plan.Risk.Level == model.JobRiskL3 && !reviewer.IsSuperAdmin {
			return nil, nil, apperrors.Forbidden("reviewer no longer authorized")
		}
	}
	plan.Attempt = e.Attempt
	return owner, plan, nil
}

func (s *Service) dispatchWave(ctx context.Context, owner *model.User, e *model.JobExecution, plan *preparedExecution, rows []*model.JobExecutionTarget) error {
	step := e.CurrentStep
	mat, ok := plan.Materials[step]
	if !ok {
		return errors.New("invalid pinned step")
	}
	var ids []uint64
	resources := map[uint64]string{}
	maxWave := 0
	for _, r := range rows {
		maxWave = max(maxWave, r.Wave)
		if r.TaskID != 0 || r.State != model.JobTargetPending || len(ids) >= min(e.Policy.BatchSize, e.Policy.Concurrency) {
			continue
		}
		ids = append(ids, r.AgentID)
		resources[r.AgentID] = r.ResourceID
	}
	if len(ids) == 0 {
		return errStaleWave
	}
	now := s.nowFn().UTC()
	action := model.OpsActionRunArtifact
	var payload []byte
	if mat.File != nil {
		action = model.OpsActionFileDistribute
		payload, _ = json.Marshal(map[string]any{"artifact_id": mat.File.ID, "sha256": mat.File.SHA256, "filename": mat.File.Filename, "target_path": mat.Path, "mode": "0644", "timeout_sec": plan.Timeouts[step]})
	} else {
		v := mat.Version
		name := fmt.Sprintf("job-script-%d-v%d%s", mat.Script.ID, v.Version, allowedInterpreters[v.Interpreter])
		if v.ContentHash != sha256Hex([]byte(v.Content)) {
			return errors.New("script content differs from published digest")
		}
		art, err := s.artifact.SaveSystemArtifact(ctx, owner, e.ProjectID, mat.Script.Name, name, "text/plain", strings.NewReader(v.Content), int64(len(v.Content)))
		if err != nil {
			return err
		}
		payload, _ = json.Marshal(map[string]any{"artifact_id": art.ID, "sha256": art.SHA256, "filename": name, "interpreter": v.Interpreter, "args": []string{}, "env": plan.ScriptEnvs[step], "timeout_sec": plan.Timeouts[step]})
	}
	w := opssvc.WorkflowDispatch{ID: e.ID, Kind: "job", Attempt: e.Attempt, Before: e.DispatchBefore, Resources: resources}
	w.Bind = func(tx *gorm.DB, task *model.OpsTask, ots []*model.OpsTaskTarget) error {
		fields := map[string]any{"revision": e.Revision + 1, "updated_at": now, "status": model.JobExecRunning, "message": ""}
		if e.StartedAt == nil {
			fields["started_at"] = now
		}
		q := tx.Model(&model.JobExecution{}).Where("id=? AND revision=? AND current_step=? AND status IN ? AND cancel_requested=?", e.ID, e.Revision, step, []string{model.JobExecPending, model.JobExecRunning}, false).Updates(fields)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return errStaleWave
		}
		for _, ot := range ots {
			q = tx.Model(&model.JobExecutionTarget{}).Where("execution_id=? AND agent_id=? AND task_id=0 AND state=?", e.ID, ot.AgentID, model.JobTargetPending).
				Updates(map[string]any{"task_id": task.ID, "ops_target_id": ot.ID, "updated_at": now, "wave": maxWave + 1})
			if q.Error != nil {
				return q.Error
			}
			if q.RowsAffected != 1 {
				return errStaleWave
			}
		}
		if e.JobType == model.JobTypePlaybook {
			var st model.JobExecutionStep
			if err := tx.Where("execution_id=? AND ordinal=?", e.ID, step).First(&st).Error; err != nil {
				return err
			}
			var tasks []uint64
			if st.TaskIDsJSON != "" {
				if err := json.Unmarshal([]byte(st.TaskIDsJSON), &tasks); err != nil {
					return err
				}
			}
			taskIDs, _ := json.Marshal(append(tasks, task.ID))
			if st.StartedAt == nil {
				st.StartedAt = &now
			}
			st.TaskIDsJSON, st.TaskID, st.Status = string(taskIDs), task.ID, model.JobTargetRunning
			return tx.Save(&st).Error
		}
		return nil
	}
	_, err := s.ops.CreateWorkflow(ctx, owner, e.ProjectID, action, ids, payload, w)
	return err
}

func (s *Service) requestCancellation(ctx context.Context, e *model.JobExecution) error {
	return s.repo.JobTx(ctx, e.ID, func(tx *gorm.DB, cur *model.JobExecution) error {
		if isTerminalExecStatus(cur.Status) {
			return nil
		}
		return tx.Model(cur).Updates(map[string]any{"cancel_requested": true, "revision": cur.Revision + 1}).Error
	})
}
func (s *Service) failPending(ctx context.Context, e *model.JobExecution, cause error) {
	_ = s.repo.JobTx(ctx, e.ID, func(tx *gorm.DB, cur *model.JobExecution) error {
		if cur.Revision != e.Revision || isTerminalExecStatus(cur.Status) {
			return nil
		}
		now := s.nowFn().UTC()
		q := tx.Model(&model.JobExecutionTarget{}).Where("execution_id=? AND task_id=0 AND state=?", e.ID, model.JobTargetPending).
			Updates(map[string]any{"state": model.JobTargetCanceled, "finished_at": now, "message": "dispatch stopped"})
		if q.Error != nil {
			return q.Error
		}
		if err := queueAlert(tx, cur, model.JobExecFailed, now); err != nil {
			return err
		}
		return tx.Model(cur).Updates(map[string]any{"status": model.JobExecFailed, "target_canceled": cur.TargetCanceled + int(q.RowsAffected), "revision": cur.Revision + 1, "message": truncate(cause.Error(), 480), "finished_at": now}).Error
	})
}

func (s *Service) retryInput(ctx context.Context, project, id uint64) (ExecutionInput, error) {
	var in ExecutionInput
	e, err := s.loadExecution(ctx, project, id)
	if err != nil {
		return in, err
	}
	if e.RetriedBy != 0 || e.CancelRequested || e.TargetUnknown != 0 || e.Status != model.JobExecFailed && e.Status != model.JobExecPartial {
		return in, apperrors.Conflict("only confirmed failures may be retried once")
	}
	if e.JobType != model.JobTypeScript && e.CurrentStep > 1 {
		return in, apperrors.Conflict("a partially completed playbook must not replay earlier steps")
	}
	rows, err := s.repo.ListExecutionTargets(ctx, id)
	if err != nil {
		return in, err
	}
	in = ExecutionInput{RetryOf: id, JobType: e.JobType, Version: e.RefVersion, Policy: e.Policy, attempt: e.Attempt + 1}
	if e.JobType == model.JobTypeScript {
		in.ScriptID = e.RefID
	} else {
		in.PlaybookID = e.RefID
	}
	if err := json.Unmarshal([]byte(e.ParamsJSON), &in.Params); err != nil {
		return in, err
	}
	for _, r := range rows {
		if r.State == model.JobTargetUnknown {
			return in, apperrors.Conflict("reconcile unknown targets first")
		}
		if r.State == model.JobTargetFailed {
			a, err := s.agents.GetByID(ctx, r.AgentID)
			if err != nil || a.ProjectID != project || a.AgentUUID != r.ResourceID {
				return in, apperrors.Conflict("retry target changed")
			}
			in.Selector.AgentIDs = append(in.Selector.AgentIDs, r.AgentID)
		}
	}
	if len(in.Selector.AgentIDs) == 0 {
		return in, apperrors.Conflict("no confirmed failures eligible for retry")
	}
	return in, nil
}
func sameRetry(old, in ExecutionInput, targets []TargetInfo) bool {
	p, _ := normalizePolicy(in.Policy)
	if old.Policy != p {
		return false
	}
	if in.Params == nil {
		in.Params = map[string]any{}
	}
	a, _ := json.Marshal(old.Params)
	b, _ := json.Marshal(in.Params)
	ids := make([]uint64, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, t.AgentID)
	}
	slices.Sort(old.Selector.AgentIDs)
	return slices.Equal(ids, old.Selector.AgentIDs) && string(a) == string(b)
}
func (s *Service) RetryExecution(ctx context.Context, operator *model.User, projectID, id uint64, token, expectedHash string) (*ExecutionView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	in, err := s.retryInput(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	in.ApprovalToken = token
	in.ExpectedHash = expectedHash
	in.attempt = 0
	return s.CreateExecution(ctx, operator, projectID, in)
}

// advance records receipts under a row lock, then prepares a single wave outside
// the transaction. The dispatch callback fences concurrent replicas by revision.
func (s *Service) advance(ctx context.Context, id uint64) error {
	var selected *model.JobExecution
	var targets []*model.JobExecutionTarget
	err := s.repo.JobTx(ctx, id, func(tx *gorm.DB, e *model.JobExecution) error {
		if isTerminalExecStatus(e.Status) {
			return nil
		}
		oldStatus := e.Status
		if err := tx.Where("execution_id=?", id).Order("id").Find(&targets).Error; err != nil {
			return err
		}
		if len(targets) == 0 {
			return errors.New("job has no target snapshot")
		}
		var opsRows []model.OpsTaskTarget
		if ids := distinctTaskIDs(targets); len(ids) > 0 {
			if err := tx.Where("task_id IN ?", ids).Find(&opsRows).Error; err != nil {
				return err
			}
		}
		receipts := map[uint64]model.OpsTaskTarget{}
		for _, ot := range opsRows {
			receipts[ot.ID] = ot
		}
		now := s.nowFn().UTC()
		active, waiting, denied := 0, 0, false
		for _, r := range targets {
			if r.TaskID == 0 {
				if r.State == model.JobTargetPending {
					waiting++
				}
				continue
			}
			ot, ok := receipts[r.OpsTargetID]
			if !ok || ot.TaskID != r.TaskID || ot.AgentID != r.AgentID || ot.BoundResource != r.ResourceID {
				ot = model.OpsTaskTarget{Status: model.OpsTargetUnknown, Message: "missing or inconsistent agent receipt"}
			}
			state, exit, msg := mapOpsTargetState(ot.Status, ot.Message, ot.ResultJSON)
			if state == model.JobTargetRunning || state == model.JobTargetPending {
				active++
			}
			if state == model.JobTargetDenied {
				denied = true
			}
			msg = truncate(msg, 500)
			if state == r.State && exit == r.ExitCode && msg == r.Message && ot.ResultJSON == r.ResultJSON {
				continue
			}
			r.State, r.ExitCode, r.Message, r.ResultJSON = state, exit, msg, ot.ResultJSON
			r.StartedAt, r.FinishedAt, r.UpdatedAt = ot.StartedAt, ot.FinishedAt, now
			if r.StartedAt == nil {
				r.StartedAt = ot.LeasedAt
			}
			if err := tx.Save(r).Error; err != nil {
				return err
			}
		}
		success, failed, unknown, canceled, _ := countTargetStates(targets)
		e.TargetSuccess, e.TargetFailed, e.TargetUnknown, e.TargetCanceled = success, failed, unknown, canceled
		e.UpdatedAt = now
		e.Revision++
		stop := failed > 0 && ((e.Policy.FailurePercent == 0 || e.Policy.MaxFailures > 0) && failed > e.Policy.MaxFailures || e.Policy.FailurePercent > 0 && failed*100 > e.Policy.FailurePercent*len(targets))
		if (stop || e.CancelRequested || denied || canceled > 0) && waiting > 0 {
			q := tx.Model(&model.JobExecutionTarget{}).Where("execution_id=? AND task_id=0 AND state=?", id, model.JobTargetPending).Updates(map[string]any{"state": model.JobTargetCanceled, "finished_at": now, "message": "remaining wave stopped"})
			if q.Error != nil {
				return q.Error
			}
			e.TargetCanceled += int(q.RowsAffected)
			waiting = 0
		}
		e.Status = model.JobExecRunning
		switch {
		case unknown > 0:
			e.Status, e.Message = model.JobExecUnknown, "waiting for reconciliation"
		case active > 0:
		case waiting > 0:
			selected = e
		default:
			status := model.JobExecFailed
			switch {
			case e.CancelRequested || e.TargetCanceled == len(targets):
				status = model.JobExecCanceled
			case success == len(targets):
				status = model.JobExecSucceeded
			case success > 0:
				status = model.JobExecPartial
			}
			e.Status, e.FinishedAt, e.Message = status, &now, truncate(stepMessage(targets), 480)
			if stop {
				e.Message = "failure limit exceeded: " + e.Message
			}
			if denied {
				e.Message = "policy denied: " + e.Message
			}
			if e.CancelRequested {
				e.Message = "canceled by operator"
			}
			if e.JobType == model.JobTypePlaybook {
				var steps []model.JobExecutionStep
				if err := tx.Where("execution_id=?", id).Order("ordinal").Find(&steps).Error; err != nil {
					return err
				}
				if e.CurrentStep < 1 || e.CurrentStep > len(steps) {
					return errors.New("inconsistent step snapshot")
				}
				st := &steps[e.CurrentStep-1]
				st.Status, st.FinishedAt, st.Message = status, &now, e.Message
				if err := tx.Save(st).Error; err != nil {
					return err
				}
				if !e.CancelRequested && !denied && e.TargetCanceled == 0 && e.CurrentStep < len(steps) && (status == model.JobExecSucceeded || st.ContinueOnError && !stop) {
					e.CurrentStep++
					e.Status, e.FinishedAt, e.Message = model.JobExecRunning, nil, ""
					for _, r := range targets {
						r.State, r.ExitCode, r.Message, r.ResultJSON = model.JobTargetPending, -1, "", ""
						r.FinishedAt, r.StartedAt, r.TaskID, r.OpsTargetID, r.Wave = nil, nil, 0, 0, 0
					}
					if err := tx.Model(&model.JobExecutionTarget{}).Where("execution_id=?", id).Updates(map[string]any{"state": model.JobTargetPending, "exit_code": -1, "message": "", "result_json": "", "task_id": 0, "ops_target_id": 0, "wave": 0, "started_at": nil, "finished_at": nil}).Error; err != nil {
						return err
					}
					e.TargetSuccess, e.TargetFailed, e.TargetUnknown, e.TargetCanceled = 0, 0, 0, 0
					selected = e
				} else if e.Status == model.JobExecSucceeded {
					for _, prev := range steps {
						if prev.Status != model.JobExecSucceeded {
							e.Status = model.JobExecPartial
							break
						}
					}
				}
			}
		}
		if oldStatus != e.Status {
			if err := queueAlert(tx, e, e.Status, now); err != nil {
				return err
			}
		}
		return tx.Save(e).Error
	})
	if err != nil || selected == nil {
		return err
	}
	owner, plan, err := s.resumePlan(ctx, selected, targets)
	if err == nil {
		err = s.dispatchWave(ctx, owner, selected, plan, targets)
	}
	if errors.Is(err, errStaleWave) {
		return nil
	}
	if err != nil && ctx.Err() == nil {
		s.failPending(ctx, selected, err)
	}
	return err
}

func (s *Service) AdvanceActive(ctx context.Context) error {
	var firstErr error
	for after := uint64(0); ; {
		ids, err := s.repo.ActiveJobs(ctx, after)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.advance(ctx, id); err != nil && firstErr == nil {
				firstErr = err
			}
			after = id
		}
		if len(ids) < 100 {
			return firstErr
		}
	}
}
