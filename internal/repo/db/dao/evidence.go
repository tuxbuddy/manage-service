package dao

import (
	"context"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Apply resource and id predicates before LIMIT, including for older case links.
// Kind names are literal, dotted segments, never SQL patterns.
type EvidenceQuery struct {
	ID, Resource, Kind string
	Limit              int
}

func (q EvidenceQuery) scope(db *gorm.DB, resource, id, kind string) *gorm.DB {
	if q.Resource != "" {
		db = db.Where(resource+" = ?", q.Resource)
	}
	if q.ID != "" {
		db = db.Where(id+" = ?", q.ID)
	}
	if q.Kind != "" && kind != "" {
		prefix := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(q.Kind)
		db = db.Where("("+kind+" = ? OR "+kind+" LIKE ? ESCAPE '!')", q.Kind, prefix+".%")
	}
	return db.Limit(q.Limit)
}
func (r *PatchRepository) AssessmentEvidence(ctx context.Context, project uint64, q EvidenceQuery) ([]*model.PatchAssessment, error) {
	var rows []*model.PatchAssessment
	db := r.db.WithContext(ctx).Where("project_id=? AND evidence_id<>''", project)
	err := q.scope(db, "resource_id", "evidence_id", "evidence_kind").Order("evaluated_at DESC, id DESC").Find(&rows).Error
	return rows, err
}
func (r *PatchRepository) VersionEvidence(ctx context.Context, project uint64, q EvidenceQuery) ([]*model.PatchPlanTarget, error) {
	var rows []*model.PatchPlanTarget
	db := r.db.WithContext(ctx).Model(&model.PatchPlanTarget{}).Select("patch_plan_targets.*").Joins("JOIN patch_plans AS p ON p.id=patch_plan_targets.plan_id").
		Where("p.project_id=? AND verification_id<>'' AND verified_at IS NOT NULL", project)
	err := q.scope(db, "resource_id", "verification_id", "").Order("verified_at DESC, patch_plan_targets.id DESC").Find(&rows).Error
	return rows, err
}
func (r *VerificationRepository) VerificationEvidence(ctx context.Context, project uint64, q EvidenceQuery) ([]*model.VerificationTask, error) {
	var rows []*model.VerificationTask
	db := r.db.WithContext(ctx).Where("project_id=? AND evidence_id<>''", project)
	err := q.scope(db, "resource_id", "evidence_id", "").Order("updated_at DESC,id DESC").Find(&rows).Error
	return rows, err
}
func (r *DiagnosisRepository) DiagnosisEvidence(ctx context.Context, project uint64, q EvidenceQuery) ([]*model.DiagnosisTask, error) {
	var rows []*model.DiagnosisTask
	db := r.db.WithContext(ctx).Where("project_id=? AND status=?", project, model.DiagnosisTaskSucceeded)
	if q.ID != "" {
		suffix, ok := strings.CutPrefix(q.ID, "diag-")
		id, err := strconv.ParseUint(suffix, 10, 64)
		if err != nil || !ok || id == 0 {
			return nil, nil
		}
		db = db.Where("id=?", id)
		q.ID = ""
	}
	if q.Kind == "diagnosis" {
		q.Kind = ""
	} else if q.Kind != "" {
		tail, ok := strings.CutPrefix(q.Kind, "diagnosis.")
		if !ok {
			return nil, nil
		}
		q.Kind = tail
	}
	err := q.scope(db, "resource_id", "id", "template").Order("updated_at DESC,id DESC").Find(&rows).Error
	return rows, err
}
func (r *BPFTelemetryRepository) EventEvidence(ctx context.Context, project uint64, q EvidenceQuery) ([]*model.BPFKernelEvent, error) {
	var rows []*model.BPFKernelEvent
	db := r.db.WithContext(ctx).Model(&model.BPFKernelEvent{}).Select("bpf_kernel_events.*").
		Joins("JOIN agents AS a ON a.id=bpf_kernel_events.agent_id AND a.agent_uuid=bpf_kernel_events.resource_id").
		Where("a.project_id=?", project)
	err := q.scope(db, "bpf_kernel_events.resource_id", "event_id", "kind").Order("observed_at DESC,bpf_kernel_events.id DESC").Find(&rows).Error
	return rows, err
}
