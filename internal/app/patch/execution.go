package patch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

var errStaleWave = errors.New("patch wave changed during dispatch")

func allowedState(p *model.PatchPlan) bool {
	return p.Status == model.PatchPlanRunning || p.Status == model.PatchPlanUnknown
}
func readyForDispatch(p *model.PatchPlan, pop []*model.PatchPlanTarget, now time.Time) error {
	if p.CancelRequested || p.Status != model.PatchPlanRunning {
		return errStaleWave
	}
	if p.DispatchBefore != nil && !now.Before(*p.DispatchBefore) {
		return apperrors.Forbidden("patch dispatch window closed")
	}
	reboot := p.RebootApprovalID != 0
	binding, err := snapshot(p, pop, reboot)
	if err != nil {
		return err
	}
	actual, err := approval.ParamsHash(0, binding)
	expected, id := p.ApprovalHash, p.ApprovalID
	if reboot {
		expected, id = p.RebootHash, p.RebootApprovalID
	}
	if err != nil || id == 0 || actual != expected {
		return apperrors.Forbidden("params_mismatch: approval no longer matches plan")
	}
	return nil
}
func (s *Service) dispatch(ctx context.Context, actor *model.User, p *model.PatchPlan, t *model.PatchPlanTarget) error {
	reboot := p.RebootApprovalID != 0
	action := model.OpsActionPatchApply
	var payload json.RawMessage
	if reboot {
		action = model.OpsActionReboot
		payload = json.RawMessage(`{"delay_sec":60,"timeout_sec":30}`)
	} else {
		var pins []missingPatch
		if err := json.Unmarshal([]byte(t.PackagesJSON), &pins); err != nil || len(pins) == 0 {
			return errors.New("invalid pin list")
		}
		pkgs := []map[string]string{}
		for _, m := range pins {
			if !validPin(t.Family, m.Package, m.Fixed) {
				return apperrors.BadRequest("invalid package pin")
			}
			pkgs = append(pkgs, map[string]string{"name": m.Package, "version": m.Fixed, "expected": m.Installed})
		}
		payload, _ = json.Marshal(map[string]any{"packages": pkgs, "timeout_sec": 600})
	}
	now := s.nowFn().UTC()
	w := opssvc.WorkflowDispatch{ID: p.ID, Kind: "patch", Attempt: 1, Before: p.DispatchBefore, Resources: map[uint64]string{t.AgentID: t.ResourceID}}
	w.Bind = func(tx *gorm.DB, task *model.OpsTask, _ []*model.OpsTaskTarget) error {
		var plan model.PatchPlan
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&plan, p.ID).Error; err != nil {
			return err
		}
		if plan.Revision != p.Revision || plan.CancelRequested || plan.Status != model.PatchPlanRunning || plan.ApprovalHash != p.ApprovalHash || plan.RebootHash != p.RebootHash || plan.PolicyJSON != p.PolicyJSON {
			return errStaleWave
		}
		fields := map[string]any{"stage": model.PatchStageInstalling, "message": "queued for agent", "updated_at": now}
		condition := "ops_task_id=0"
		if reboot {
			fields["reboot_ops_task_id"] = task.ID
			fields["reboot_status"] = "requested"
			fields["stage"] = model.PatchStageRebootPending
			condition = "reboot_ops_task_id=0 AND needs_reboot=true"
		} else {
			fields["ops_task_id"] = task.ID
			fields["started_at"] = now
		}
		q := tx.Model(&model.PatchPlanTarget{}).Where("id=? AND plan_id=? AND agent_id=? AND resource_id=? AND wave=? AND stage=? AND packages_json=?", t.ID, p.ID, t.AgentID, t.ResourceID, t.Wave, model.PatchStageWaiting, t.PackagesJSON).Where(condition).Updates(fields)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return errStaleWave
		}
		return nil
	}
	_, err := s.ops.CreateWorkflow(ctx, actor, p.ProjectID, action, []uint64{t.AgentID}, payload, w)
	return err
}

// reserveWave runs under the plan row lock. The persisted wave is resumed
// after a crash, and the next wave is reserved only after the last receipt.
func reserveWave(tx *gorm.DB, p *model.PatchPlan, targets []*model.PatchPlanTarget, now time.Time) ([]*model.PatchPlanTarget, error) {
	var policy PlanPolicy
	if err := json.Unmarshal([]byte(p.PolicyJSON), &policy); err != nil || policy.BatchSize < 1 || policy.BatchSize > 500 {
		return nil, errors.New("invalid patch policy")
	}
	reboot := p.RebootApprovalID != 0
	failed, done, unknown, active, awaiting, wave, phaseFailures := 0, 0, 0, 0, 0, 0, 0
	var waiting, reserved []*model.PatchPlanTarget
	for _, t := range targets {
		wave = max(wave, t.Wave)
		switch t.Stage {
		case model.PatchStageInstalling, model.PatchStageVerifying, model.PatchStageUnknown, model.PatchStageRebootPending:
			if t.Stage != model.PatchStageRebootPending || t.RebootOpsTaskID != 0 {
				if err := observe(tx, p, t, now); err != nil {
					return nil, err
				}
				if err := tx.Save(t).Error; err != nil {
					return nil, err
				}
			}
		}
		switch t.Stage {
		case model.PatchStageWaiting:
			if t.Wave == 0 {
				waiting = append(waiting, t)
			} else {
				reserved = append(reserved, t)
			}
		case model.PatchStageFailed, model.PatchStageCanceled:
			failed++
			if !reboot || t.NeedsReboot {
				phaseFailures++
			}
		case model.PatchStageDone:
			done++
		case model.PatchStageUnknown:
			unknown++
		case model.PatchStageRebootPending:
			if t.RebootOpsTaskID == 0 {
				awaiting++
			} else {
				active++
			}
		default:
			active++
		}
	}
	p.Status = model.PatchPlanRunning
	p.UpdatedAt = now
	stop := ""
	switch {
	case p.CancelRequested:
		stop = "canceled by operator"
	case phaseFailures > policy.MaxFailures:
		stop = "failure threshold exceeded"
	case p.DispatchBefore != nil && !now.Before(*p.DispatchBefore):
		stop = "execution window closed"
	}
	if (len(waiting)+len(reserved) > 0) && stop != "" {
		p.Message = stop
		p.Revision++
		for _, t := range append(waiting, reserved...) {
			t.Stage = model.PatchStageCanceled
			t.Message = stop
			t.FinishedAt = &now
			if reboot {
				t.RebootStatus = "canceled"
			}
			if err := tx.Save(t).Error; err != nil {
				return nil, err
			}
			failed++
		}
		waiting = nil
		reserved = nil
	}
	if unknown > 0 {
		p.Status = model.PatchPlanUnknown
		p.Message = "awaiting reconciliation; subsequent batches paused"
		return nil, nil
	}
	if len(reserved) > 0 {
		return reserved, nil
	}
	if active > 0 {
		return nil, nil
	}
	if len(waiting) > 0 {
		p.Revision++
		batch := waiting[:min(len(waiting), policy.BatchSize)]
		for _, t := range batch {
			t.Wave = wave + 1
			if err := tx.Model(t).Update("wave", t.Wave).Error; err != nil {
				return nil, err
			}
		}
		p.Message = fmt.Sprintf("batch %d", wave+1)
		return batch, nil
	}
	if awaiting > 0 && !p.CancelRequested {
		p.Status = model.PatchPlanRebootPending
		p.Message = "separate reboot approval required"
		return nil, nil
	}
	switch {
	case p.CancelRequested:
		p.Status = model.PatchPlanCanceled
	case failed == 0 && done == len(targets):
		p.Status = model.PatchPlanSucceeded
		p.Message = "all target versions verified"
	case done > 0:
		p.Status = model.PatchPlanPartial
	default:
		p.Status = model.PatchPlanFailed
	}
	p.FinishedAt = &now
	p.VerifyPending = !p.CancelRequested && p.StartedAt != nil && p.VerificationRunID == 0
	return nil, nil
}

func (s *Service) advance(ctx context.Context, id uint64) error {
	var batch []*model.PatchPlanTarget
	var p *model.PatchPlan
	now := s.nowFn().UTC()
	err := s.repo.PlanTx(ctx, id, func(tx *gorm.DB, plan *model.PatchPlan, targets []*model.PatchPlanTarget) error {
		if !allowedState(plan) {
			return nil
		}
		p = plan
		var err error
		batch, err = reserveWave(tx, p, targets, now)
		if err != nil {
			return err
		}
		if len(batch) > 0 {
			if err := readyForDispatch(p, targets, now); err != nil {
				return err
			}
		}
		return tx.Save(p).Error
	})
	if err != nil || len(batch) == 0 {
		return err
	}
	owner, reviewer := p.OperatorID, p.ReviewerID
	if p.RebootApprovalID != 0 {
		owner, reviewer = p.RebootOperatorID, p.RebootReviewerID
	}
	actor, authErr := s.activeAdmin(ctx, p.ProjectID, owner)
	if authErr == nil {
		_, authErr = s.activeAdmin(ctx, p.ProjectID, reviewer)
	}
	for _, t := range batch {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		dispatchErr := authErr
		if dispatchErr == nil {
			agent, e := s.agents.GetByID(ctx, t.AgentID)
			if e != nil {
				return e
			}
			if !agent.AgentInstalled || agent.ProjectID != p.ProjectID || agent.AgentUUID != t.ResourceID || agent.OSFamily != t.Family || agent.Arch != t.Arch || agent.Status != model.AgentStatusAllowed || s.nowFn().UTC().Sub(agent.LastSeenAt) > s.offlineThreshold() {
				dispatchErr = apperrors.Forbidden("agent unavailable or identity changed")
			}
		}
		if dispatchErr == nil {
			dispatchErr = s.dispatch(ctx, actor, p, t)
		}
		if dispatchErr == nil || errors.Is(dispatchErr, errStaleWave) {
			continue
		}
		if err := s.repo.PlanTx(ctx, id, func(tx *gorm.DB, current *model.PatchPlan, _ []*model.PatchPlanTarget) error {
			if current.Revision != p.Revision {
				return nil
			}
			return tx.Model(&model.PatchPlanTarget{}).Where("id=? AND stage=?", t.ID, model.PatchStageWaiting).Updates(map[string]any{"stage": model.PatchStageFailed, "message": truncate(dispatchErr.Error(), 500), "finished_at": s.nowFn().UTC()}).Error
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) CancelPlan(ctx context.Context, operator *model.User, project, planID uint64) (*PlanView, error) {
	if err := s.projects.RequireAdmin(ctx, operator, project); err != nil {
		return nil, err
	}
	var tasks []uint64
	err := s.repo.PlanTx(ctx, planID, func(tx *gorm.DB, p *model.PatchPlan, targets []*model.PatchPlanTarget) error {
		if p.ProjectID != project {
			return apperrors.Forbidden("plan outside project")
		}
		if !allowedState(p) && p.Status != model.PatchPlanDraft && p.Status != model.PatchPlanRebootPending {
			return apperrors.BadRequest("plan already closed")
		}
		p.Revision++
		p.CancelRequested = true
		p.Status = model.PatchPlanRunning
		p.Message = "cancellation requested"
		for _, t := range targets {
			if t.RebootOpsTaskID != 0 {
				tasks = append(tasks, t.RebootOpsTaskID)
			} else if t.OpsTaskID != 0 {
				tasks = append(tasks, t.OpsTaskID)
			}
		}
		return tx.Save(p).Error
	})
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if _, err := s.ops.Cancel(ctx, operator, task); err != nil {
			return nil, err
		}
	}
	if err := s.advance(ctx, planID); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, operator, project, planID)
}
func (s *Service) ReconcilePlan(ctx context.Context, operator *model.User, project, planID uint64) (*PlanView, error) {
	if err := s.projects.RequireAdmin(ctx, operator, project); err != nil {
		return nil, err
	}
	view, err := s.GetPlan(ctx, operator, project, planID)
	if err != nil {
		return nil, err
	}
	for _, t := range view.Targets {
		if t.Stage != model.PatchStageUnknown {
			continue
		}
		id := t.OpsTaskID
		if t.RebootOpsTaskID != 0 {
			id = t.RebootOpsTaskID
		}
		if id != 0 {
			if _, err := s.ops.Reconcile(ctx, operator, id); err != nil {
				return nil, err
			}
		}
	}
	if err := s.advance(ctx, planID); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, operator, project, planID)
}
