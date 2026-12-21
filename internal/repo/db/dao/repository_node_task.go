package dao

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

// NodeTaskRepository 远程节点任务队列。
type NodeTaskRepository struct {
	db *gorm.DB
}

func NewNodeTaskRepository() *NodeTaskRepository {
	return &NodeTaskRepository{db: db.GetDB()}
}

func (r *NodeTaskRepository) Create(ctx context.Context, row *model.RepositoryNodeTask) error {
	return r.db.WithContext(ctx).Create(row).Error
}

// Claim 原子领取指定节点的 pending 任务并设置租约。
func (r *NodeTaskRepository) Claim(ctx context.Context, nodeID uint64, limit int, lease time.Duration) (
	[]*model.RepositoryNodeTask, error,
) {
	if limit <= 0 || limit > 20 {
		limit = 3
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	var claimed []*model.RepositoryNodeTask
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidates []*model.RepositoryNodeTask
		if err := tx.Where("node_id = ? AND status = ?", nodeID, model.NodeTaskPending).
			Order("id ASC").Limit(limit).Find(&candidates).Error; err != nil {
			return err
		}
		for _, row := range candidates {
			result := tx.Model(&model.RepositoryNodeTask{}).
				Where("id = ? AND status = ?", row.ID, model.NodeTaskPending).
				Updates(map[string]any{
					"status": model.NodeTaskRunning, "lease_until": leaseUntil,
					"started_at": now, "progress": 10,
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				continue
			}
			row.Status, row.LeaseUntil, row.StartedAt, row.Progress = model.NodeTaskRunning, &leaseUntil, &now, 10
			claimed = append(claimed, row)
			_ = tx.Model(&model.RepositoryTask{}).Where("id = ?", row.TaskID).
				Updates(map[string]any{"status": model.TaskStatusRunning}).Error
		}
		return nil
	})
	return claimed, err
}

// Heartbeat 刷新运行中任务的租约与进度。
func (r *NodeTaskRepository) Heartbeat(ctx context.Context, nodeID, id uint64, progress int,
	lease time.Duration,
) error {
	leaseUntil := time.Now().UTC().Add(lease)
	fields := map[string]any{"lease_until": leaseUntil}
	if progress > 0 {
		fields["progress"] = progress
	}
	return r.db.WithContext(ctx).Model(&model.RepositoryNodeTask{}).
		Where("id = ? AND node_id = ? AND status = ?", id, nodeID, model.NodeTaskRunning).
		Updates(fields).Error
}

// Finish 结束任务并返回更新后的记录。
//
// CAS 守卫：仅 running 可转入终态。任务被用户取消（canceled）或租约过期
// 被回收重新入队（pending）后，迟到/重复的 worker 上报不得再把状态改写
// 成 success/failed（此前「先读后无条件写」会让取消丢失或被重派的任务
// 被旧执行者抢先完成）。
func (r *NodeTaskRepository) Finish(ctx context.Context, nodeID, id uint64, status, message, result string) (
	*model.RepositoryNodeTask, error,
) {
	now := time.Now().UTC()
	fields := map[string]any{
		"status": status, "message": truncate(message, 1024), "result_json": result,
		"finished_at": now, "lease_until": nil,
	}
	if status == model.NodeTaskSuccess {
		fields["progress"] = 100
	}
	res := r.db.WithContext(ctx).Model(&model.RepositoryNodeTask{}).
		Where("id = ? AND node_id = ? AND status = ?", id, nodeID, model.NodeTaskRunning).
		Updates(fields)
	if res.Error != nil {
		return nil, res.Error
	}
	var row model.RepositoryNodeTask
	if err := r.db.WithContext(ctx).Where("id = ? AND node_id = ?", id, nodeID).First(&row).Error; err != nil {
		return nil, err
	}
	if res.RowsAffected == 0 {
		if row.Status == model.NodeTaskCanceled {
			return nil, fmt.Errorf("task already canceled")
		}
		return nil, fmt.Errorf("task is not running (status=%s)", row.Status)
	}
	return &row, nil
}

// MarkFailedAfterApply 结果应用失败时把已成功的节点任务改判失败
// （仅允许 success → failed，不覆盖取消态）。
func (r *NodeTaskRepository) MarkFailedAfterApply(ctx context.Context, nodeID, id uint64,
	message, result string,
) error {
	now := time.Now().UTC()
	return r.db.WithContext(ctx).Model(&model.RepositoryNodeTask{}).
		Where("id = ? AND node_id = ? AND status = ?", id, nodeID, model.NodeTaskSuccess).
		Updates(map[string]any{
			"status": model.NodeTaskFailed, "message": truncate(message, 1024),
			"result_json": result, "finished_at": now, "lease_until": nil,
		}).Error
}

// MarkCanceled 把节点任务收敛为 canceled（用户取消与 worker 上报并发竞态时，
// 晚到的成功上报不得让节点任务与已取消的父任务状态不一致）。
func (r *NodeTaskRepository) MarkCanceled(ctx context.Context, nodeID, id uint64, message string) error {
	now := time.Now().UTC()
	return r.db.WithContext(ctx).Model(&model.RepositoryNodeTask{}).
		Where("id = ? AND node_id = ?", id, nodeID).
		Updates(map[string]any{
			"status": model.NodeTaskCanceled, "message": truncate(message, 1024),
			"finished_at": now, "lease_until": nil,
		}).Error
}

// RequeueExpired 将租约过期的 running 任务重新放回 pending。
func (r *NodeTaskRepository) RequeueExpired(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	var expired []*model.RepositoryNodeTask
	if err := r.db.WithContext(ctx).Where("status = ? AND lease_until IS NOT NULL AND lease_until < ?",
		model.NodeTaskRunning, now).Find(&expired).Error; err != nil {
		return 0, err
	}
	if len(expired) == 0 {
		return 0, nil
	}
	ids := make([]uint64, 0, len(expired))
	taskIDs := make([]uint64, 0, len(expired))
	for _, row := range expired {
		ids = append(ids, row.ID)
		taskIDs = append(taskIDs, row.TaskID)
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.RepositoryNodeTask{}).Where("id IN ?", ids).
			Updates(map[string]any{"status": model.NodeTaskPending, "lease_until": nil, "progress": 0}).Error; err != nil {
			return err
		}
		return tx.Model(&model.RepositoryTask{}).Where("id IN ?", taskIDs).
			Updates(map[string]any{"status": model.TaskStatusPending}).Error
	})
	return int64(len(ids)), err
}

// HasActive 判断同一节点/仓库/类型是否已有待执行或运行中的任务。
func (r *NodeTaskRepository) HasActive(ctx context.Context, nodeID, repositoryID uint64, taskType string) (bool, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.RepositoryNodeTask{}).
		Where("node_id = ? AND repository_id = ? AND type = ? AND status IN ?",
			nodeID, repositoryID, taskType, []string{model.NodeTaskPending, model.NodeTaskRunning}).
		Count(&count).Error
	return count > 0, err
}

// Get 读取节点任务。
func (r *NodeTaskRepository) Get(ctx context.Context, nodeID, id uint64) (*model.RepositoryNodeTask, error) {
	var row model.RepositoryNodeTask
	if err := r.db.WithContext(ctx).Where("id = ? AND node_id = ?", id, nodeID).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// GetByTaskID 通过控制面任务 ID 查节点任务。
func (r *NodeTaskRepository) GetByTaskID(ctx context.Context, repositoryID, taskID uint64) (*model.RepositoryNodeTask, error) {
	var row model.RepositoryNodeTask
	if err := r.db.WithContext(ctx).Where("repository_id = ? AND task_id = ?", repositoryID, taskID).
		First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// CancelByTaskID 取消尚未完成的节点任务。
func (r *NodeTaskRepository) CancelByTaskID(ctx context.Context, repositoryID, taskID uint64) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryNodeTask{}).
		Where("repository_id = ? AND task_id = ? AND status IN ?", repositoryID, taskID,
			[]string{model.NodeTaskPending, model.NodeTaskRunning}).
		Updates(map[string]any{"status": model.NodeTaskCanceled, "message": "canceled by user",
			"finished_at": time.Now().UTC(), "lease_until": nil}).Error
}

// RequeueByTaskID 把失败/取消的节点任务重新放回 pending；不存在时返回 false。
func (r *NodeTaskRepository) RequeueByTaskID(ctx context.Context, repositoryID, taskID uint64) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.RepositoryNodeTask{}).
		Where("repository_id = ? AND task_id = ? AND status IN ?", repositoryID, taskID,
			[]string{model.NodeTaskFailed, model.NodeTaskCanceled}).
		Updates(map[string]any{"status": model.NodeTaskPending, "message": "requeued",
			"progress": 0, "result_json": "", "lease_until": nil,
			"started_at": nil, "finished_at": nil})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// ListByRepository 返回仓库最近下发给节点的任务。
func (r *NodeTaskRepository) ListByRepository(ctx context.Context, repositoryID uint64, limit int) (
	[]*model.RepositoryNodeTask, error,
) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows []*model.RepositoryNodeTask
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).
		Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// truncate 收敛 oekit stringx 单源（字节预算：任务消息列宽）。
func truncate(value string, max int) string {
	out, _ := stringx.TruncBytes(value, max)
	return out
}
