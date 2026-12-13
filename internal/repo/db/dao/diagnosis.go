package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// DiagnosisRepository 远程内核诊断任务（issue #9）：单节点单行生命周期，
// 租约/收割/卸载确认与统一 Task Domain 投影。
type DiagnosisRepository struct {
	db *gorm.DB
}

func NewDiagnosisRepository() *DiagnosisRepository {
	return &DiagnosisRepository{db: db.GetDB()}
}

func (r *DiagnosisRepository) Create(ctx context.Context, task *model.DiagnosisTask) error {
	return r.db.WithContext(ctx).Create(task).Error
}

func (r *DiagnosisRepository) GetByID(ctx context.Context, id uint64) (*model.DiagnosisTask, error) {
	var task model.DiagnosisTask
	if err := r.db.WithContext(ctx).First(&task, id).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

// ListTasks 项目维度倒序列表（状态/模板/节点过滤可选）。
func (r *DiagnosisRepository) ListTasks(ctx context.Context, projectID uint64,
	status, template string, agentID uint64, limit, offset int,
) ([]*model.DiagnosisTask, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).Where("project_id = ?", projectID)
	if status != "" {
		query = query.Where("status = ?", status)
	}
	if template != "" {
		query = query.Where("template = ?", template)
	}
	if agentID > 0 {
		query = query.Where("agent_id = ?", agentID)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var tasks []*model.DiagnosisTask
	err := query.Order("id DESC").Offset(offset).Limit(limit).Find(&tasks).Error
	return tasks, total, err
}

// ListByAgent 节点维度倒序列表（Pull 的卸载指令派发用）。
func (r *DiagnosisRepository) ListByAgent(ctx context.Context, agentID uint64,
	statuses []string, limit int,
) ([]*model.DiagnosisTask, error) {
	var tasks []*model.DiagnosisTask
	err := r.db.WithContext(ctx).
		Where("agent_id = ? AND status IN ?", agentID, statuses).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

func (r *DiagnosisRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).Where("id = ?", id).Updates(fields).Error
}

// Lease 原子领取：pending → leased（CAS 防止与取消并发时把已取消任务发出去）。
func (r *DiagnosisRepository) Lease(ctx context.Context, id uint64, now time.Time) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Where("id = ? AND status = ?", id, model.DiagnosisTaskPending).
		Updates(map[string]any{"status": model.DiagnosisTaskLeased, "leased_at": now, "updated_at": now})
	return result.RowsAffected == 1, result.Error
}

// CancelPending 领取前取消（pending 无副作用，直接终态）。
func (r *DiagnosisRepository) cancelInFlight(ctx context.Context, id uint64,
	message string, now time.Time,
) error {
	return r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Where("id = ? AND status IN ?", id,
			[]string{model.DiagnosisTaskLeased, model.DiagnosisTaskRunning}).
		Updates(map[string]any{
			"status": model.DiagnosisTaskCanceled, "message": message,
			"finished_at": now, "updated_at": now,
		}).Error
}

// CancelTask 显式取消：
//   - pending：从未领取，无副作用，直接终态；
//   - leased/running：置 canceled 并等待节点下次拉取时收到卸载指令回传
//     probe_unload 确认（UnloadConfirmed 由 Report 补记）；
//   - unknown：节点可能仍在采样——取消语义同样是「先卸载再结案」，置
//     canceled 后由卸载指令驱动节点停止采样；这正是诊断域对 unknown 的
//     人工处置出口。
func (r *DiagnosisRepository) CancelTask(ctx context.Context, id uint64,
	message string, now time.Time,
) error {
	if err := r.cancelInFlight(ctx, id, message, now); err != nil {
		return err
	}
	return r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Where("id = ? AND status = ?", id, model.DiagnosisTaskPending).
		Updates(map[string]any{
			"status": model.DiagnosisTaskCanceled, "message": message,
			"finished_at": now, "updated_at": now,
		}).Error
}

// ListLeasedBefore 圈出租约可能已过期的候选行（leased_at < cutoff；
// 精判由调用方按各自 duration 逐行完成）。
func (r *DiagnosisRepository) ListLeasedBefore(ctx context.Context, cutoff time.Time,
	limit int,
) ([]*model.DiagnosisTask, error) {
	var tasks []*model.DiagnosisTask
	err := r.db.WithContext(ctx).
		Where("status IN ? AND leased_at < ?",
			[]string{model.DiagnosisTaskLeased, model.DiagnosisTaskRunning}, cutoff).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

// ReapLeasedByID 把单个租约超时（领取后 duration+grace 内未回传）的任务
// 置为 unknown：探针可能仍在节点上运行，控制面只是丢了回执。卸载确认由
// 重连对账（Pull 派发卸载指令 → probe_unload 回传）收敛。
func (r *DiagnosisRepository) ReapLeasedByID(ctx context.Context, id uint64,
	cutoff time.Time, now time.Time, message string,
) (int64, error) {
	result := r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Where("id = ? AND status IN ? AND leased_at < ?",
			id, []string{model.DiagnosisTaskLeased, model.DiagnosisTaskRunning}, cutoff).
		Updates(map[string]any{
			"status": model.DiagnosisTaskUnknown, "message": message,
			"finished_at": now, "updated_at": now,
		})
	return result.RowsAffected, result.Error
}

// ReapUnclaimed 把创建后超时仍未领取的 pending 任务置为 failed：
// 从未被领取 ⇒ 探针从未挂载，无副作用争议，直接失败（不落 unknown）。
func (r *DiagnosisRepository) ReapUnclaimed(ctx context.Context, cutoff time.Time,
	now time.Time, message string,
) (int64, error) {
	result := r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Where("status = ? AND created_at < ?", model.DiagnosisTaskPending, cutoff).
		Updates(map[string]any{
			"status": model.DiagnosisTaskFailed, "message": message,
			"finished_at": now, "updated_at": now,
		})
	return result.RowsAffected, result.Error
}

// CountInFlightByAgent 统计节点在途（pending/leased/running）诊断任务数
// （告警联动「单节点并发诊断数上限」防风暴用，issue #10）。
func (r *DiagnosisRepository) CountInFlightByAgent(ctx context.Context, agentID uint64,
) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Where("agent_id = ? AND status IN ?", agentID,
			[]string{model.DiagnosisTaskPending, model.DiagnosisTaskLeased, model.DiagnosisTaskRunning}).
		Count(&total).Error
	return total, err
}

// CountInFlightGlobal 统计控制面全部在途诊断任务数（「全局并发上限」：
// 大面积故障时避免向全节点同时下发高开销探针形成诊断风暴，issue #10）。
func (r *DiagnosisRepository) CountInFlightGlobal(ctx context.Context) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Where("status IN ?",
			[]string{model.DiagnosisTaskPending, model.DiagnosisTaskLeased, model.DiagnosisTaskRunning}).
		Count(&total).Error
	return total, err
}
