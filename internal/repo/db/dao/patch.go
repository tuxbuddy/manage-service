package dao

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// PatchRepository 补丁管理（Patch Center）持久化。
type PatchRepository struct{ db *gorm.DB }

func NewPatchRepository() *PatchRepository { return &PatchRepository{db: db.GetDB()} }

// PlanTx serializes advancement across scheduler leadership changes and
// explicit reconcile requests. The latest targets are read under the same lock.
func (r *PatchRepository) PlanTx(ctx context.Context, id uint64, fn func(*gorm.DB, *model.PatchPlan, []*model.PatchPlanTarget) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var p model.PatchPlan
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&p, id).Error; err != nil {
			return err
		}
		var targets []*model.PatchPlanTarget
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("plan_id=?", id).Order("id ASC").Find(&targets).Error; err != nil {
			return err
		}
		return fn(tx, &p, targets)
	}, &sql.TxOptions{ReadOnly: false}) // fn persists the transition under the same row lock.
}
func (r *PatchRepository) ActivePlans(ctx context.Context) ([]*model.PatchPlan, error) {
	var rows []*model.PatchPlan
	err := r.db.WithContext(ctx).Where("status IN ?", []string{model.PatchPlanRunning, model.PatchPlanUnknown}).Order("updated_at ASC,id ASC").Find(&rows).Error
	return rows, err
}
func (r *PatchRepository) ClaimSchedule(ctx context.Context, row *model.PatchSchedule, now, next time.Time) (bool, error) {
	q := r.db.WithContext(ctx).Model(&model.PatchSchedule{}).Where("id=? AND enabled=?", row.ID, true)
	fields := map[string]any{"updated_at": now, "next_run_at": next}
	if row.NextRunAt == nil {
		q = q.Where("next_run_at IS NULL")
	} else {
		q = q.Where("next_run_at=? AND next_run_at<=?", *row.NextRunAt, now)
		fields["last_run_at"] = now
	}
	res := q.Updates(fields)
	return res.RowsAffected == 1 && row.NextRunAt != nil, res.Error
}
func (r *PatchRepository) EvaluationInputs(ctx context.Context, project, agent uint64) ([]*model.VulnerabilityFinding, []*model.PatchCatalog, error) {
	var fs []*model.VulnerabilityFinding
	var catalog []*model.PatchCatalog
	db := r.db.WithContext(ctx)
	if err := db.Where("project_id=? AND agent_id=? AND status=?", project, agent, model.VulnStatusOpen).Order("id").Find(&fs).Error; err != nil {
		return nil, nil, err
	}
	err := db.Where("project_id=? AND source=?", project, model.PatchSourceManual).Order("id").Find(&catalog).Error
	return fs, catalog, err
}

func (r *PatchRepository) LatestAgentAssessments(ctx context.Context, project uint64) ([]*model.PatchAssessment, error) {
	var rows []*model.PatchAssessment
	latest := r.db.WithContext(ctx).Model(&model.PatchAssessment{}).Select("MAX(id)").Where("project_id=?", project).Group("agent_id")
	err := r.db.WithContext(ctx).Where("project_id=? AND id IN (?)", project, latest).Find(&rows).Error
	return rows, err
}

func (r *PatchRepository) PendingArchives(ctx context.Context, now time.Time) ([]*model.PatchPlan, error) {
	var plans []*model.PatchPlan
	err := r.db.WithContext(ctx).Where("origin=? AND verification_run_id>0 AND case_id='' AND (case_next_attempt IS NULL OR case_next_attempt<=?)", "remediation", now).Order("case_next_attempt ASC,id ASC").Limit(10).Find(&plans).Error
	return plans, err
}
func (r *PatchRepository) ClaimArchive(ctx context.Context, p *model.PatchPlan, now time.Time) (bool, error) {
	delay := time.Minute << min(6, p.CaseAttempts)
	q := r.db.WithContext(ctx).Model(&model.PatchPlan{}).Where("id=? AND case_id='' AND case_attempts=? AND (case_next_attempt IS NULL OR case_next_attempt<=?)", p.ID, p.CaseAttempts, now).
		Updates(map[string]any{"case_next_attempt": now.Add(delay), "case_attempts": p.CaseAttempts + 1})
	return q.RowsAffected == 1, q.Error
}

// ---- 补丁目录 ----

// CatalogFindings uses a stable cursor so a concurrent resolution cannot shift
// every later page or hide advisories in a large project.
func (r *PatchRepository) CatalogFindings(ctx context.Context, project, after uint64) ([]*model.VulnerabilityFinding, error) {
	var rows []*model.VulnerabilityFinding
	err := r.db.WithContext(ctx).Where("project_id=? AND status=? AND id>? AND fixed_version<>''", project, model.VulnStatusOpen, after).Order("id ASC").Limit(500).Find(&rows).Error
	return rows, err
}

func (r *PatchRepository) UpsertCatalog(ctx context.Context, rows []*model.PatchCatalog) error {
	if len(rows) == 0 {
		return nil
	}
	fields := []string{"title", "kind", "severity", "cve_ids_json", "os_version_range", "repo_id", "repo_revision_id", "reboot_required", "source", "updated_at"}
	updates := clause.AssignmentColumns(fields)
	// Syncs must never remove an operator's explicit reboot requirement or turn
	// a manual advisory into an automatic one. These are fixed column names.
	if rows[0].Source == model.PatchSourceVuln {
		for i, field := range fields {
			incoming := "excluded." + field
			if r.db.Name() == "mysql" {
				incoming = "VALUES(" + field + ")"
			}
			updates[i].Value = gorm.Expr("CASE WHEN source = ? THEN "+field+" ELSE "+incoming+" END", model.PatchSourceManual)
		}
	}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "project_id"}, {Name: "advisory_id"}, {Name: "package_name"},
			{Name: "fixed_version"}, {Name: "arch"}, {Name: "distro"}},
		DoUpdates: updates,
	}).CreateInBatches(rows, 200).Error
}

func (r *PatchRepository) ListCatalog(ctx context.Context, projectID uint64, severity, keyword string,
	page, pageSize int,
) ([]*model.PatchCatalog, int64, error) {
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	q := r.db.WithContext(ctx).Model(&model.PatchCatalog{}).Where("project_id = ?", projectID)
	if severity != "" {
		q = q.Where("severity = ?", severity)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("package_name LIKE ? OR title LIKE ? OR cve_ids_json LIKE ?", like, like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.PatchCatalog
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

// ---- 基线 ----

func (r *PatchRepository) CreateBaseline(ctx context.Context, row *model.PatchBaseline) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *PatchRepository) GetBaseline(ctx context.Context, id uint64) (*model.PatchBaseline, error) {
	var row model.PatchBaseline
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *PatchRepository) ListBaselines(ctx context.Context, projectID uint64) ([]*model.PatchBaseline, error) {
	var rows []*model.PatchBaseline
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id DESC").Find(&rows).Error
	return rows, err
}

func (r *PatchRepository) DeleteBaseline(ctx context.Context, projectID, id uint64) error {
	return r.db.WithContext(ctx).Where("project_id = ? AND id = ?", projectID, id).
		Delete(&model.PatchBaseline{}).Error
}

// ---- 评估 ----

func (r *PatchRepository) CreateAssessmentRun(ctx context.Context, run *model.PatchAssessmentRun,
	assessments []*model.PatchAssessment, itemsByAssessment [][]*model.PatchAssessmentItem,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if run.PlanID > 0 {
			var plan model.PatchPlan
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id=?", run.ProjectID).First(&plan, run.PlanID).Error; err != nil {
				return err
			}
			if !plan.VerifyPending || plan.VerificationRunID != 0 {
				run.ID = plan.VerificationRunID
				return nil
			}
		}
		if err := tx.Create(run).Error; err != nil {
			return err
		}
		if run.PlanID > 0 {
			if err := tx.Model(&model.PatchPlan{}).Where("id=?", run.PlanID).Updates(map[string]any{"verify_pending": false, "verification_run_id": run.ID}).Error; err != nil {
				return err
			}
		}
		if len(assessments) > 0 {
			for _, a := range assessments {
				a.RunID = run.ID
			}
			if err := tx.CreateInBatches(assessments, 200).Error; err != nil {
				return err
			}
		}
		all := make([]*model.PatchAssessmentItem, 0)
		for i, a := range assessments {
			if i >= len(itemsByAssessment) {
				continue
			}
			for _, it := range itemsByAssessment[i] {
				it.AssessmentID = a.ID
				all = append(all, it)
			}
		}
		if run.PlanID != 0 {
			var targets []*model.PatchPlanTarget
			if err := tx.Where("plan_id=? AND stage=? AND verified_at IS NOT NULL", run.PlanID, model.PatchStageDone).Find(&targets).Error; err != nil {
				return err
			}
			for _, t := range targets {
				var pins []struct {
					Package string   `json:"package"`
					IDs     []uint64 `json:"finding_ids"`
				}
				if err := json.Unmarshal([]byte(t.PackagesJSON), &pins); err != nil {
					return err
				}
				for i, a := range assessments {
					if a.AgentID != t.AgentID || a.ResourceID != t.ResourceID || a.EvidenceQuality != "valid" {
						continue
					}
					for _, m := range pins {
						if len(m.IDs) == 0 {
							continue
						}
						for _, item := range itemsByAssessment[i] {
							if item.PackageName != m.Package || !item.Satisfied {
								continue
							}
							// Resolve only the exact approved rows still covered by this freshly
							// observed version. A newer scanner observation takes precedence.
							if err := tx.Model(&model.VulnerabilityFinding{}).Where("id IN ? AND project_id=? AND agent_id=? AND package_name=? AND vulnerability_id=? AND fixed_version=? AND status=? AND last_seen_at<=?", m.IDs, run.ProjectID, a.AgentID, m.Package, item.AdvisoryID, item.RequiredVersion, model.VulnStatusOpen, *t.VerifiedAt).Updates(map[string]any{"status": model.VulnStatusResolved, "resolved_at": run.FinishedAt}).Error; err != nil {
								return err
							}
						}
					}
				}
			}
		}
		if len(all) > 0 {
			return tx.CreateInBatches(all, 500).Error
		}
		return nil
	})
}

func (r *PatchRepository) UpdateAssessmentRun(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.PatchAssessmentRun{}).Where("id = ?", id).Updates(fields).Error
}

func (r *PatchRepository) GetAssessmentRun(ctx context.Context, id uint64) (*model.PatchAssessmentRun, error) {
	var row model.PatchAssessmentRun
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *PatchRepository) ListAssessmentRuns(ctx context.Context, projectID, baselineID uint64, limit int) (
	[]*model.PatchAssessmentRun, error,
) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := r.db.WithContext(ctx).Where("project_id = ?", projectID)
	if baselineID > 0 {
		q = q.Where("baseline_id = ?", baselineID)
	}
	var rows []*model.PatchAssessmentRun
	err := q.Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

func (r *PatchRepository) ListAssessments(ctx context.Context, runID uint64) ([]*model.PatchAssessment, error) {
	var rows []*model.PatchAssessment
	err := r.db.WithContext(ctx).Where("run_id = ?", runID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *PatchRepository) ListAssessmentItems(ctx context.Context, assessmentID uint64) (
	[]*model.PatchAssessmentItem, error,
) {
	var rows []*model.PatchAssessmentItem
	err := r.db.WithContext(ctx).Where("assessment_id = ?", assessmentID).Order("id ASC").Find(&rows).Error
	return rows, err
}

// ---- 治理计划 ----

func (r *PatchRepository) CreatePlan(ctx context.Context, plan *model.PatchPlan,
	targets []*model.PatchPlanTarget,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(plan).Error; err != nil {
			return err
		}
		for _, t := range targets {
			t.PlanID = plan.ID
		}
		if len(targets) > 0 {
			if err := tx.CreateInBatches(targets, 200).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *PatchRepository) GetPlan(ctx context.Context, id uint64) (*model.PatchPlan, error) {
	var row model.PatchPlan
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *PatchRepository) UpdatePlan(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.PatchPlan{}).Where("id = ?", id).Updates(fields).Error
}

func (r *PatchRepository) ListPlans(ctx context.Context, projectID uint64, status string, page, pageSize int) (
	[]*model.PatchPlan, int64, error,
) {
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	q := r.db.WithContext(ctx).Model(&model.PatchPlan{}).Where("project_id = ?", projectID)
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.PatchPlan
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

func (r *PatchRepository) ListPlanTargets(ctx context.Context, planID uint64) ([]*model.PatchPlanTarget, error) {
	var rows []*model.PatchPlanTarget
	err := r.db.WithContext(ctx).Where("plan_id = ?", planID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *PatchRepository) UpdatePlanTarget(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.PatchPlanTarget{}).Where("id = ?", id).Updates(fields).Error
}

// ---- 调度 ----

func (r *PatchRepository) CreateSchedule(ctx context.Context, row *model.PatchSchedule) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *PatchRepository) ListSchedules(ctx context.Context, projectID uint64) ([]*model.PatchSchedule, error) {
	var rows []*model.PatchSchedule
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id DESC").Find(&rows).Error
	return rows, err
}

func (r *PatchRepository) DeleteSchedule(ctx context.Context, projectID, id uint64) error {
	return r.db.WithContext(ctx).Where("project_id = ? AND id = ?", projectID, id).
		Delete(&model.PatchSchedule{}).Error
}

// ListAllEnabledSchedules 返回全部启用的补丁评估调度（跨项目，调度器使用）。
func (r *PatchRepository) ListAllEnabledSchedules(ctx context.Context) ([]*model.PatchSchedule, error) {
	var rows []*model.PatchSchedule
	err := r.db.WithContext(ctx).Where("enabled = ?", true).Order("id ASC").Find(&rows).Error
	return rows, err
}

// UpdateSchedule 更新调度字段（next_run_at / last_run_at 等）。
func (r *PatchRepository) UpdateSchedule(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.PatchSchedule{}).Where("id = ?", id).Updates(fields).Error
}

// ListVerifyPendingPlans 返回重启完成后待自动复评的计划。
func (r *PatchRepository) ListVerifyPendingPlans(ctx context.Context) ([]*model.PatchPlan, error) {
	var rows []*model.PatchPlan
	err := r.db.WithContext(ctx).Where("verify_pending = ?", true).Order("id ASC").Find(&rows).Error
	return rows, err
}

// Only an explicit failure from the leased agent counts. Never infer failure
// from a local denial, canceled target, missing evidence or lost receipt.
func (r *PatchRepository) FailedInstallReceipts(ctx context.Context, p *model.PatchPlan) (map[uint64]time.Time, error) {
	var rows []model.OpsTaskTarget
	err := r.db.WithContext(ctx).Table("ops_task_targets AS ot").
		Select("ot.agent_id,ot.finished_at").
		Joins("JOIN patch_plan_targets AS pt ON pt.ops_task_id=ot.task_id AND pt.agent_id=ot.agent_id AND pt.resource_id=ot.bound_resource").
		Joins("JOIN ops_tasks AS task ON task.id=ot.task_id").
		Where("pt.plan_id=? AND task.project_id=? AND task.workflow=? AND task.workflow_id=? AND task.action=?", p.ID, p.ProjectID, "patch", p.ID, model.OpsActionPatchApply).
		Where("ot.leased_at IS NOT NULL AND ot.finished_at IS NOT NULL AND ot.status=? AND ot.reported_status=?", model.OpsTargetFailed, model.OpsTargetFailed).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := map[uint64]time.Time{}
	for _, r := range rows {
		if r.FinishedAt != nil {
			out[r.AgentID] = *r.FinishedAt
		}
	}
	return out, nil
}
