package patch

import (
	"context"
	"encoding/json"
	"fmt"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func retryable(p *model.PatchPlan) bool {
	return (p.Status == model.PatchPlanFailed || p.Status == model.PatchPlanPartial) && !p.VerifyPending && p.VerificationRunID != 0 && !p.CancelRequested
}

// RetryPlan creates a new, unapproved draft. The caller cannot supply a
// selector, package list, policy or credentials from the previous attempt.
func (s *Service) RetryPlan(ctx context.Context, u *model.User, project, id uint64) (*model.PatchPlan, error) {
	if err := s.projects.RequireAdmin(ctx, u, project); err != nil {
		return nil, err
	}
	prev, err := s.GetPlan(ctx, u, project, id)
	if err != nil {
		return nil, err
	}
	if !retryable(prev.PatchPlan) {
		return nil, apperrors.BadRequest("请先核对回执并完成复评，仅失败或部分失败的计划可重试")
	}
	if _, err := snapshot(prev.PatchPlan, prev.Targets, false); err != nil {
		return nil, err
	}
	in := PlanInput{Name: fmt.Sprintf("重试计划 #%d", id), BaselineID: prev.BaselineID, Policy: prev.Policy, Origin: prev.Origin, retryOf: id, retryTargets: map[uint64]*model.PatchPlanTarget{}}
	for _, t := range prev.Targets {
		if t.Stage == model.PatchStageUnknown {
			return nil, apperrors.BadRequest("请先核对状态未知的主机")
		}
		if t.FailedReceiptAt != nil {
			in.Selector.AgentIDs = append(in.Selector.AgentIDs, t.AgentID)
			in.retryTargets[t.AgentID] = t
		}
	}
	if len(in.Selector.AgentIDs) == 0 {
		return nil, apperrors.BadRequest("没有明确回报安装失败的主机")
	}
	// A diagnosis is scoped to a single resource. For mixed batches the original
	// evidence remains linked via retry_of, without copying unrelated evidence.
	if len(prev.Targets) == 1 {
		in.EvidenceRefs = prev.EvidenceRefs
	}
	return s.CreatePlan(ctx, u, project, in)
}

func retrySubset(old *model.PatchPlanTarget, t targetInfo, eval evaluation) ([]missingPatch, error) {
	if old == nil || old.ResourceID != t.ResourceID || old.Family != t.Family || old.Arch != t.Arch {
		return nil, apperrors.Forbidden("重试目标身份已变化")
	}
	if old.FailedReceiptAt == nil || !eval.oldest.After(*old.FailedReceiptAt) {
		return nil, apperrors.BadRequest(fmt.Sprintf("请等待主机 #%d 上报安装失败后的完整清单", t.AgentID))
	}
	var pins []missingPatch
	if json.Unmarshal([]byte(old.PackagesJSON), &pins) != nil || len(pins) == 0 {
		return nil, apperrors.BadRequest("原始补丁清单无效")
	}
	known := map[string]missingPatch{}
	for _, m := range pins {
		known[m.Package] = m
	}
	var out []missingPatch
	for _, m := range eval.missing {
		orig, ok := known[m.Package]
		if !ok {
			continue
		}
		if orig.Fixed != m.Fixed {
			return nil, apperrors.BadRequest("修复版本已变化，请重新评估并创建计划")
		}
		orig.Installed = m.Installed
		orig.Reboot = orig.Reboot || m.Reboot
		out = append(out, orig)
	}
	return out, nil
}
