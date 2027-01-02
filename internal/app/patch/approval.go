package patch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func (s *Service) activeAdmin(ctx context.Context, project, id uint64) (*model.User, error) {
	if id == 0 {
		return nil, apperrors.Forbidden("active project administrator required")
	}
	user, err := dao.NewUserRepository().GetByID(ctx, id)
	if err != nil || user.Status != model.UserStatusActive {
		return nil, apperrors.Forbidden("inactive patch operator")
	}
	if err := s.projects.RequireAdmin(ctx, user, project); err != nil {
		return nil, err
	}
	return user, nil
}

func windowEnd(p PlanPolicy, now time.Time) *time.Time {
	if p.WindowEnd == "" {
		return nil
	}
	now = now.UTC()
	end, _ := time.Parse("15:04", p.WindowEnd)
	end = time.Date(now.Year(), now.Month(), now.Day(), end.Hour(), end.Minute(), 0, 0, time.UTC)
	if !end.After(now) {
		end = end.Add(24 * time.Hour)
	}
	return &end
}

func snapshot(p *model.PatchPlan, targets []*model.PatchPlanTarget, reboot bool) (json.RawMessage, error) {
	identity, patches := planHashes(targets)
	if len(targets) == 0 || identity != p.TargetHash || patches != p.PatchesHash {
		return nil, apperrors.Forbidden("params_mismatch: target or package snapshot changed")
	}
	binding, err := planBinding(p)
	if err != nil {
		return nil, apperrors.BadRequest("invalid plan binding")
	}
	if !reboot {
		return binding, nil
	}
	var ids []uint64
	for _, t := range targets {
		if t.NeedsReboot && t.InstalledAt != nil {
			ids = append(ids, t.AgentID)
		}
	}
	if len(ids) == 0 {
		return nil, apperrors.BadRequest("no verified hosts require reboot")
	}
	return json.Marshal(map[string]any{"action": approval.ActionPatchReboot, "plan": binding, "targets": ids, "delay_sec": 60})
}

func approvalAction(reboot bool) (string, string, string) {
	if reboot {
		return approval.ActionPatchReboot, "patch.reboot", model.PatchPlanRebootPending
	}
	return approval.ActionPatchApply, "patch.plan", model.PatchPlanDraft
}
func (s *Service) grant(ctx context.Context, operator *model.User, project, planID uint64, reboot bool) (*approval.Credential, error) {
	if err := s.projects.RequireAdmin(ctx, operator, project); err != nil {
		return nil, err
	}
	actor, err := s.activeAdmin(ctx, project, operator.ID)
	if err != nil {
		return nil, err
	}
	view, err := s.GetPlan(ctx, actor, project, planID)
	if err != nil {
		return nil, err
	}
	action, template, status := approvalAction(reboot)
	if view.Status != status || view.CancelRequested {
		return nil, apperrors.BadRequest("plan cannot be approved at this stage")
	}
	for _, target := range view.Targets {
		if reboot && target.Stage != model.PatchStageRebootPending {
			continue
		}
		if (!reboot && !target.Capabilities.Apply) || (reboot && !target.Capabilities.Reboot) {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %d does not advertise %s in inventory", target.AgentID, action))
		}
	}
	params, err := snapshot(view.PatchPlan, view.Targets, reboot)
	if err != nil {
		return nil, err
	}
	return approval.Grant(ctx, approval.GrantInput{Action: action, ProjectID: project, Template: template, Params: params,
		RiskLevel: model.PatchSeverityHigh, GrantedByID: actor.ID, GrantedByName: opName(actor), TTL: approvalTTL})
}
func (s *Service) GrantApproval(ctx context.Context, operator *model.User, project, planID uint64) (*approval.Credential, error) {
	return s.grant(ctx, operator, project, planID, false)
}
func (s *Service) GrantRebootApproval(ctx context.Context, operator *model.User, project, planID uint64) (*approval.Credential, error) {
	return s.grant(ctx, operator, project, planID, true)
}
func (s *Service) ExecutePlan(ctx context.Context, operator *model.User, project, planID uint64, token string) (*PlanView, error) {
	return s.begin(ctx, operator, project, planID, token, false)
}
func (s *Service) RequestReboot(ctx context.Context, operator *model.User, project, planID uint64, token string) (*PlanView, error) {
	return s.begin(ctx, operator, project, planID, token, true)
}
func (s *Service) begin(ctx context.Context, operator *model.User, project, planID uint64, token string, reboot bool) (*PlanView, error) {
	if err := s.projects.RequireAdmin(ctx, operator, project); err != nil {
		return nil, err
	}
	actor, err := s.activeAdmin(ctx, project, operator.ID)
	if err != nil {
		return nil, err
	}
	view, err := s.GetPlan(ctx, actor, project, planID)
	if err != nil {
		return nil, err
	}
	action, template, status := approvalAction(reboot)
	if view.Status != status || view.CancelRequested {
		return nil, apperrors.BadRequest("plan cannot run at this stage")
	}
	if strings.TrimSpace(token) == "" {
		approval.RejectedCounter(action, approval.ReasonMissing)
		return nil, apperrors.Forbidden(action + " requires a one-time approval credential")
	}
	for _, target := range view.Targets {
		if reboot && target.Stage != model.PatchStageRebootPending {
			continue
		}
		if (!reboot && !target.Capabilities.Apply) || (reboot && !target.Capabilities.Reboot) {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %d does not advertise %s in inventory", target.AgentID, action))
		}
	}
	params, err := snapshot(view.PatchPlan, view.Targets, reboot)
	if err != nil {
		return nil, err
	}
	policy, err := normalizePolicy(view.Policy)
	if err != nil {
		return nil, err
	}
	now := s.nowFn().UTC()
	if !policyWithinWindow(policy, now) {
		return nil, apperrors.BadRequest(fmt.Sprintf("outside execution window %s-%s UTC", policy.WindowStart, policy.WindowEnd))
	}
	before := windowEnd(policy, now)
	if reboot && before != nil && !now.Add(time.Minute).Before(*before) {
		return nil, apperrors.BadRequest("insufficient time in the reboot window")
	}
	cred, err := approval.Consume(ctx, approval.ConsumeInput{Token: strings.TrimSpace(token), Action: action, Template: template, ProjectID: project, Params: params})
	if err != nil {
		if approval.IsRejected(err) {
			return nil, apperrors.Forbidden(err.Error())
		}
		return nil, apperrors.WrapDB(err)
	}
	if _, err := s.activeAdmin(ctx, project, cred.GrantedByID); err != nil {
		return nil, err
	}
	err = s.repo.PlanTx(ctx, planID, func(tx *gorm.DB, p *model.PatchPlan, targets []*model.PatchPlanTarget) error {
		if p.ProjectID != project || p.Status != status || p.CancelRequested || p.Revision != view.Revision {
			return apperrors.BadRequest("plan changed while authorizing")
		}
		actual, err := snapshot(p, targets, reboot)
		if err != nil {
			return err
		}
		hash, err := approval.ParamsHash(0, actual)
		if err != nil || hash != cred.ParamsHash {
			return apperrors.Forbidden("params_mismatch")
		}
		if reboot {
			p.RebootOperatorID = actor.ID
			p.RebootReviewerID = cred.GrantedByID
			p.RebootApprovalID = cred.ID
			p.RebootHash = hash
			// Reserve the final minute for the node's delayed shutdown.
			if before != nil {
				cutoff := before.Add(-time.Minute)
				before = &cutoff
			}
			for _, t := range targets {
				if t.Stage == model.PatchStageRebootPending && t.NeedsReboot && t.InstalledAt != nil {
					if err := tx.Model(t).Updates(map[string]any{"stage": model.PatchStageWaiting, "wave": 0, "reboot_status": "queued", "message": "approved for reboot"}).Error; err != nil {
						return err
					}
				}
			}
		} else {
			p.OperatorID = actor.ID
			p.ReviewerID = cred.GrantedByID
			p.ApprovalID = cred.ID
			p.ApprovalHash = hash
			p.StartedAt = &now
		}
		p.DispatchBefore = before
		p.Revision++
		p.UpdatedAt = now
		p.Status = model.PatchPlanRunning
		p.Message = ""
		if err := tx.Model(cred).Update("consumed_by_task_id", p.ID).Error; err != nil {
			return err
		}
		return tx.Save(p).Error
	})
	if err != nil {
		return nil, err
	}
	approval.RecordCoverage(action, true)
	if err := s.advance(ctx, planID); err != nil {
		return nil, err
	}
	return s.GetPlan(ctx, actor, project, planID)
}
