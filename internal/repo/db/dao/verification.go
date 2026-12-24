package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/pkg/taskstate"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// VerificationRepository 修复效果验证任务（issue #31）。
type VerificationRepository struct {
	db *gorm.DB
}

func NewVerificationRepository() *VerificationRepository {
	return &VerificationRepository{db: db.GetDB()}
}

func (r *VerificationRepository) Create(ctx context.Context, row *model.VerificationTask) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *VerificationRepository) GetByID(ctx context.Context, id uint64) (*model.VerificationTask, error) {
	var row model.VerificationTask
	err := r.db.WithContext(ctx).Where("id = ?", id).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	return &row, err
}

// List 按项目集合/状态列出验证任务（created_at DESC, id DESC 稳定全序）。
func (r *VerificationRepository) List(ctx context.Context, projectIDs []uint64,
	status string, page, pageSize int,
) ([]*model.VerificationTask, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.VerificationTask{})
	if len(projectIDs) > 0 {
		query = query.Where("project_id IN ?", projectIDs)
	}
	if status != "" {
		query = query.Where("status = ?", status)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}
	var rows []*model.VerificationTask
	err := query.Order("created_at DESC, id DESC").
		Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

// ListPending 取待采基线的任务（worker 拉取，limit 防洪峰）。
func (r *VerificationRepository) ListPending(ctx context.Context, limit int,
) ([]*model.VerificationTask, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows []*model.VerificationTask
	err := r.db.WithContext(ctx).
		Where("status = ?", model.VerifyStatusPending).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListDueRunning 取验证窗起点锚已到的 running 任务。
//
// verify_at 语义（issue #117）：验证窗「起点锚」（基线采样时刻 +
// verify_after），窗口终点 = verify_at + verify_window_sec 由 worker 侧
// 判定（窗口长度按行不同，跨库方言无法在 SQL 内统一表达）。排序按
// verify_at 升序：最早锚定的先判定——窗口未走完被跳过的行不会占住
// 批量名额阻塞更晚的任务。
func (r *VerificationRepository) ListDueRunning(ctx context.Context, now time.Time,
	limit int,
) ([]*model.VerificationTask, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows []*model.VerificationTask
	err := r.db.WithContext(ctx).
		Where("status = ? AND verify_at IS NOT NULL AND verify_at <= ?",
			model.VerifyStatusRunning, now).
		Order("verify_at ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// MarkRunning 采完基线后 pending → running（CAS：仅 pending 行可推进，
// 并发 worker 只有一个推进成功）。
func (r *VerificationRepository) MarkRunning(ctx context.Context, id uint64,
	baselineJSON string, baselineAt, verifyAt time.Time,
) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.VerificationTask{}).
		Where("id = ? AND status = ?", id, model.VerifyStatusPending).
		Updates(map[string]any{
			"status":        model.VerifyStatusRunning,
			"baseline_json": baselineJSON,
			"baseline_at":   baselineAt,
			"verify_at":     verifyAt,
			"updated_at":    time.Now().UTC(),
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// Finish 落终态证据（CAS：仅 running 行可终结，防并发 worker 双写）。
func (r *VerificationRepository) Finish(ctx context.Context, id uint64,
	status, evidenceID, evidenceJSON, message string, finishedAt time.Time,
) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.VerificationTask{}).
		Where("id = ? AND status = ?", id, model.VerifyStatusRunning).
		Updates(map[string]any{
			"status":        status,
			"evidence_id":   evidenceID,
			"evidence_json": evidenceJSON,
			"message":       message,
			"finished_at":   finishedAt,
			"updated_at":    time.Now().UTC(),
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// Cancel 取消（CAS：仅 pending/running 可取消，终态幂等吸收）。
func (r *VerificationRepository) Cancel(ctx context.Context, id uint64,
	message string, now time.Time,
) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.VerificationTask{}).
		Where("id = ? AND status IN ?", id,
			[]string{model.VerifyStatusPending, model.VerifyStatusRunning}).
		Updates(map[string]any{
			"status":      model.VerifyStatusCanceled,
			"message":     message,
			"finished_at": now,
			"updated_at":  now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// Retry 失败/不确定后再次触发取证（闭环第 3 阶段）：回到 pending、
// 清空证据与采样痕迹、attempt_id+1。仅 failed/inconclusive/canceled 可重试。
func (r *VerificationRepository) Retry(ctx context.Context, id uint64,
	operatorID uint64, operatorName string, now time.Time,
) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.VerificationTask{}).
		Where("id = ? AND status IN ?", id,
			[]string{model.VerifyStatusFailed, model.VerifyStatusInconclusive,
				model.VerifyStatusCanceled}).
		Updates(map[string]any{
			"status":        model.VerifyStatusPending,
			"evidence_id":   "",
			"evidence_json": "",
			"baseline_json": "",
			"baseline_at":   nil,
			"verify_at":     nil,
			"message":       "",
			"finished_at":   nil,
			"attempt_id":    gorm.Expr("attempt_id + 1"),
			"operator_id":   operatorID,
			"operator_name": operatorName,
			"updated_at":    now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// ---- 统一 Task Domain 投影（issue #31 注册进跨域查询面）----

// ListUnified 验证域投影（按创建时间倒序，供统一查询面合并排序）。
func (r *VerificationRepository) ListUnified(ctx context.Context, projectIDs []uint64,
	keyword string, limit int,
) ([]*taskstate.TaskItem, error) {
	query := r.db.WithContext(ctx).Model(&model.VerificationTask{})
	if len(projectIDs) > 0 {
		query = query.Where("project_id IN ?", projectIDs)
	}
	if like := unifiedKeyword(keyword); like != "" {
		query = query.Where("case_ref LIKE ? OR message LIKE ? OR evidence_id LIKE ?", like, like, like)
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	var rows []*model.VerificationTask
	if err := query.Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]*taskstate.TaskItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, verificationTaskItem(row))
	}
	return items, nil
}

// GetUnified 验证域单条投影。
func (r *VerificationRepository) GetUnified(ctx context.Context, taskID uint64,
) ([]*taskstate.TaskItem, error) {
	var row model.VerificationTask
	if err := r.db.WithContext(ctx).Where("id = ?", taskID).First(&row).Error; err != nil {
		if unifiedNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return []*taskstate.TaskItem{verificationTaskItem(&row)}, nil
}

// verificationTaskItem 单条投影：Kind = 关联案例/诊断（有则展示），
// Summary = 消息或证据 id（列表可读且可回溯证据）。
func verificationTaskItem(row *model.VerificationTask) *taskstate.TaskItem {
	kind := "verify"
	if row.CaseRef != "" {
		kind = row.CaseRef
	}
	summary := row.Message
	if summary == "" && row.EvidenceID != "" {
		summary = "evidence=" + row.EvidenceID
	}
	return &taskstate.TaskItem{
		Domain: taskstate.DomainVerification, TaskID: row.ID,
		ProjectID: row.ProjectID, Kind: kind,
		RawStatus: row.Status, AttemptID: row.AttemptID,
		Summary: summary, OperatorName: row.OperatorName,
		ResourceID: row.ResourceID, AgentID: row.AgentID,
		CreatedAt:  formatTime(row.CreatedAt),
		FinishedAt: formatTimePtr(row.FinishedAt),
	}
}
