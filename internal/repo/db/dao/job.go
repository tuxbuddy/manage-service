package dao

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// JobRepository 作业中心（脚本 / Playbook / 目标选择器 / 调度 / 执行 / 危险规则）。
type JobRepository struct{ db *gorm.DB }

func NewJobRepository() *JobRepository { return &JobRepository{db: db.GetDB()} }

// ---- 脚本 ----

func (r *JobRepository) CreateScript(ctx context.Context, row *model.JobScript) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) UpdateScript(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.JobScript{}).Where("id = ?", id).Updates(fields).Error
}

func (r *JobRepository) GetScript(ctx context.Context, id uint64) (*model.JobScript, error) {
	var row model.JobScript
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *JobRepository) ListScripts(ctx context.Context, projectID uint64, keyword, status string,
	page, pageSize int,
) ([]*model.JobScript, int64, error) {
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	q := r.db.WithContext(ctx).Model(&model.JobScript{}).Where("project_id = ?", projectID)
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("name LIKE ? OR description LIKE ?", like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.JobScript
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

func (r *JobRepository) CreateScriptVersion(ctx context.Context, row *model.JobScriptVersion) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) GetScriptVersion(ctx context.Context, scriptID uint64, version int) (
	*model.JobScriptVersion, error,
) {
	var row model.JobScriptVersion
	err := r.db.WithContext(ctx).
		Where("script_id = ? AND version = ?", scriptID, version).First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *JobRepository) ListScriptVersions(ctx context.Context, scriptID uint64) (
	[]*model.JobScriptVersion, error,
) {
	var rows []*model.JobScriptVersion
	err := r.db.WithContext(ctx).Where("script_id = ?", scriptID).Order("version DESC").Find(&rows).Error
	return rows, err
}

// ---- Playbook ----

func (r *JobRepository) CreatePlaybook(ctx context.Context, row *model.JobPlaybook) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) UpdatePlaybook(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.JobPlaybook{}).Where("id = ?", id).Updates(fields).Error
}

func (r *JobRepository) GetPlaybook(ctx context.Context, id uint64) (*model.JobPlaybook, error) {
	var row model.JobPlaybook
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *JobRepository) ListPlaybooks(ctx context.Context, projectID uint64, keyword string,
	page, pageSize int,
) ([]*model.JobPlaybook, int64, error) {
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	q := r.db.WithContext(ctx).Model(&model.JobPlaybook{}).Where("project_id = ?", projectID)
	if keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("name LIKE ? OR description LIKE ?", like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.JobPlaybook
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

func (r *JobRepository) CreatePlaybookVersion(ctx context.Context, row *model.JobPlaybookVersion) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) GetPlaybookVersion(ctx context.Context, playbookID uint64, version int) (
	*model.JobPlaybookVersion, error,
) {
	var row model.JobPlaybookVersion
	err := r.db.WithContext(ctx).
		Where("playbook_id = ? AND version = ?", playbookID, version).First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *JobRepository) CreatePlaybookSteps(ctx context.Context, rows []*model.JobPlaybookStep) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Create(&rows).Error
}

func (r *JobRepository) ListPlaybookSteps(ctx context.Context, versionID uint64) (
	[]*model.JobPlaybookStep, error,
) {
	var rows []*model.JobPlaybookStep
	err := r.db.WithContext(ctx).Where("version_id = ?", versionID).Order("ordinal ASC").Find(&rows).Error
	return rows, err
}

// ---- 目标选择器 ----

func (r *JobRepository) CreateSelector(ctx context.Context, row *model.JobTargetSelector) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) GetSelector(ctx context.Context, id uint64) (*model.JobTargetSelector, error) {
	var row model.JobTargetSelector
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *JobRepository) ListSelectors(ctx context.Context, projectID uint64) (
	[]*model.JobTargetSelector, error,
) {
	var rows []*model.JobTargetSelector
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id DESC").Find(&rows).Error
	return rows, err
}

func (r *JobRepository) DeleteSelector(ctx context.Context, projectID, id uint64) error {
	return r.db.WithContext(ctx).Where("project_id = ? AND id = ?", projectID, id).
		Delete(&model.JobTargetSelector{}).Error
}

// ---- 调度 ----

func (r *JobRepository) CreateSchedule(ctx context.Context, row *model.JobSchedule) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) GetSchedule(ctx context.Context, id uint64) (*model.JobSchedule, error) {
	var row model.JobSchedule
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *JobRepository) UpdateSchedule(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.JobSchedule{}).Where("id = ?", id).Updates(fields).Error
}

func (r *JobRepository) DeleteSchedule(ctx context.Context, projectID, id uint64) error {
	return r.db.WithContext(ctx).Where("project_id = ? AND id = ?", projectID, id).
		Delete(&model.JobSchedule{}).Error
}

func (r *JobRepository) ListSchedules(ctx context.Context, projectID uint64) ([]*model.JobSchedule, error) {
	var rows []*model.JobSchedule
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id DESC").Find(&rows).Error
	return rows, err
}

// ---- 执行 ----

func (r *JobRepository) CreateExecution(ctx context.Context, exec *model.JobExecution,
	targets []*model.JobExecutionTarget, steps ...*model.JobExecutionStep,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(exec).Error; err != nil {
			return err
		}
		if exec.ApprovalID > 0 {
			q := tx.Model(&model.ApprovalCredential{}).Where("id=? AND consumed_at IS NOT NULL AND consumed_by_task_id=0", exec.ApprovalID).Update("consumed_by_task_id", exec.ID)
			if q.Error != nil {
				return q.Error
			}
			if q.RowsAffected != 1 {
				return errors.New("job approval is not reserved")
			}
		}
		if exec.RetryOf > 0 {
			claim := tx.Model(&model.JobExecution{}).Where("id=? AND project_id=? AND retried_by=0 AND status IN ?", exec.RetryOf, exec.ProjectID, []string{model.JobExecFailed, model.JobExecPartial}).Update("retried_by", exec.ID)
			if claim.Error != nil {
				return claim.Error
			}
			if claim.RowsAffected != 1 {
				return errors.New("execution already retried or no longer eligible")
			}
		}
		for _, st := range steps {
			st.ExecutionID = exec.ID
		}
		if len(steps) > 0 {
			if err := tx.Create(&steps).Error; err != nil {
				return err
			}
		}
		for _, t := range targets {
			t.ExecutionID = exec.ID
		}
		if len(targets) > 0 {
			if err := tx.CreateInBatches(targets, 200).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *JobRepository) GetExecution(ctx context.Context, id uint64) (*model.JobExecution, error) {
	var row model.JobExecution
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *JobRepository) UpdateExecution(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.JobExecution{}).Where("id = ?", id).Updates(fields).Error
}

func (r *JobRepository) ListExecutions(ctx context.Context, projectID uint64, status, jobType string,
	page, pageSize int,
) ([]*model.JobExecution, int64, error) {
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	q := r.db.WithContext(ctx).Model(&model.JobExecution{}).Where("project_id = ?", projectID)
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if jobType != "" {
		q = q.Where("job_type = ?", jobType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.JobExecution
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

func (r *JobRepository) ListExecutionTargets(ctx context.Context, executionID uint64) (
	[]*model.JobExecutionTarget, error,
) {
	var rows []*model.JobExecutionTarget
	err := r.db.WithContext(ctx).Where("execution_id = ?", executionID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *JobRepository) UpdateExecutionTarget(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.JobExecutionTarget{}).Where("id = ?", id).Updates(fields).Error
}

func (r *JobRepository) CreateExecutionStep(ctx context.Context, row *model.JobExecutionStep) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) UpdateExecutionStep(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.JobExecutionStep{}).Where("id = ?", id).Updates(fields).Error
}

func (r *JobRepository) ListExecutionSteps(ctx context.Context, executionID uint64) (
	[]*model.JobExecutionStep, error,
) {
	var rows []*model.JobExecutionStep
	err := r.db.WithContext(ctx).Where("execution_id = ?", executionID).Order("ordinal ASC").Find(&rows).Error
	return rows, err
}

// ---- 危险规则 ----

func (r *JobRepository) CreateDangerRule(ctx context.Context, row *model.JobDangerRule) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *JobRepository) ListDangerRules(ctx context.Context, projectID uint64) (
	[]*model.JobDangerRule, error,
) {
	var rows []*model.JobDangerRule
	err := r.db.WithContext(ctx).
		Where("project_id = ? OR project_id = 0", projectID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *JobRepository) DeleteDangerRule(ctx context.Context, projectID, id uint64) error {
	res := r.db.WithContext(ctx).
		Where("project_id = ? AND id = ?", projectID, id).Delete(&model.JobDangerRule{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// 供 service 区分未找到。
var ErrJobNotFound = errors.New("job: not found")

// ListEnabledSchedules 返回全部启用的调度（跨项目，调度器使用）。
func (r *JobRepository) ListEnabledSchedules(ctx context.Context) ([]*model.JobSchedule, error) {
	var rows []*model.JobSchedule
	err := r.db.WithContext(ctx).Where("enabled = ?", true).Order("id ASC").Find(&rows).Error
	return rows, err
}

// ListRunningExecutionsBySchedule 返回某调度下仍在运行（pending/running）的执行。
func (r *JobRepository) ListRunningExecutionsBySchedule(ctx context.Context, scheduleID uint64) (
	[]*model.JobExecution, error,
) {
	var rows []*model.JobExecution
	err := r.db.WithContext(ctx).
		Where("schedule_id = ? AND status IN ?", scheduleID, []string{model.JobExecPending, model.JobExecRunning, model.JobExecUnknown}).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

// JobTx serializes transitions on the parent before inspecting receipts.
func (r *JobRepository) JobTx(ctx context.Context, id uint64, fn func(*gorm.DB, *model.JobExecution) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row model.JobExecution
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, id).Error; err != nil {
			return err
		}
		return fn(tx, &row)
	}, &sql.TxOptions{ReadOnly: false}) // fn persists the transition under the same row lock.
}
func (r *JobRepository) ActiveJobs(ctx context.Context, after uint64) ([]uint64, error) {
	var ids []uint64
	err := r.db.WithContext(ctx).Model(&model.JobExecution{}).Where("id>? AND status IN ?", after, []string{model.JobExecPending, model.JobExecRunning, model.JobExecUnknown}).Order("id").Limit(100).Pluck("id", &ids).Error
	return ids, err
}
func (r *JobRepository) ClaimSchedule(ctx context.Context, s *model.JobSchedule, fields map[string]any) (bool, error) {
	q := r.db.WithContext(ctx).Model(&model.JobSchedule{}).Where("id=? AND enabled=? AND queued=?", s.ID, true, s.Queued)
	if s.NextRunAt == nil {
		q = q.Where("next_run_at IS NULL")
	} else {
		q = q.Where("next_run_at=?", *s.NextRunAt)
	}
	q = q.Updates(fields)
	return q.RowsAffected == 1, q.Error
}

// PublishScript and PublishPlaybook update the head and immutable version in
// one transaction. An overlapping publisher must refresh before trying again.
func (r *JobRepository) PublishScript(ctx context.Context, row *model.JobScript, v *model.JobScriptVersion, fields map[string]any) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if row.ID == 0 {
			if err := tx.Create(row).Error; err != nil {
				return err
			}
		} else {
			q := tx.Model(&model.JobScript{}).Where("id=? AND current_version=?", row.ID, v.Version-1).Updates(fields)
			if q.Error != nil {
				return q.Error
			}
			if q.RowsAffected != 1 {
				return errors.New("script version changed")
			}
		}
		v.ScriptID = row.ID
		return tx.Create(v).Error
	})
}
func (r *JobRepository) PublishPlaybook(ctx context.Context, row *model.JobPlaybook, v *model.JobPlaybookVersion, steps []*model.JobPlaybookStep, fields map[string]any) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if row.ID == 0 {
			if err := tx.Create(row).Error; err != nil {
				return err
			}
		} else {
			q := tx.Model(&model.JobPlaybook{}).Where("id=? AND current_version=?", row.ID, v.Version-1).Updates(fields)
			if q.Error != nil {
				return q.Error
			}
			if q.RowsAffected != 1 {
				return errors.New("playbook version changed")
			}
		}
		v.PlaybookID = row.ID
		if err := tx.Create(v).Error; err != nil {
			return err
		}
		for _, st := range steps {
			st.VersionID = v.ID
		}
		return tx.Create(&steps).Error
	})
}

func (r *JobRepository) PendingScheduleAlerts(ctx context.Context, now time.Time) ([]model.JobSchedule, error) {
	var rows []model.JobSchedule
	err := r.db.WithContext(ctx).Where("notify=? AND alert_next_attempt<=?", true, now).Order("alert_next_attempt, id").Limit(100).Find(&rows).Error
	return rows, err
}

func (r *JobRepository) ClaimScheduleAlert(ctx context.Context, s *model.JobSchedule, now time.Time) (bool, error) {
	q := r.db.WithContext(ctx).Model(&model.JobSchedule{}).Where("id=? AND notify=? AND alert_revision=? AND alert_next_attempt<=?", s.ID, true, s.AlertRevision, now).
		Updates(map[string]any{"alert_revision": gorm.Expr("alert_revision + 1"), "alert_next_attempt": now.Add(time.Minute)})
	return q.RowsAffected == 1, q.Error
}

func (r *JobRepository) FinishScheduleAlert(ctx context.Context, s *model.JobSchedule) error {
	return r.db.WithContext(ctx).Model(&model.JobSchedule{}).Where("id=? AND alert_revision=?", s.ID, s.AlertRevision+1).Update("alert_next_attempt", nil).Error
}
