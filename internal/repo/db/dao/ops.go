package dao

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// OpsTaskRepository 运维任务与目标。
type OpsTaskRepository struct {
	db *gorm.DB
}

func NewOpsTaskRepository() *OpsTaskRepository {
	return &OpsTaskRepository{db: db.GetDB()}
}

func (r *OpsTaskRepository) CreateWithTargets(ctx context.Context, task *model.OpsTask,
	targets []*model.OpsTaskTarget,
) error {
	return r.CreateAndBind(ctx, task, targets, nil)
}

// The task, all leases and the workflow's own target links commit together.
// A stale controller cannot publish an orphan task for the next agent poll.
func (r *OpsTaskRepository) CreateAndBind(ctx context.Context, task *model.OpsTask, targets []*model.OpsTaskTarget, bind func(*gorm.DB, *model.OpsTask, []*model.OpsTaskTarget) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(task).Error; err != nil {
			return err
		}
		if len(targets) == 0 {
			return nil
		}
		for _, target := range targets {
			target.TaskID = task.ID
		}
		// 单条批量 INSERT 替代逐行 Create（上限 500 行，事务持有时间显著缩短）。
		if err := tx.CreateInBatches(targets, 200).Error; err != nil {
			return err
		}
		if bind != nil {
			return bind(tx, task, targets)
		}
		return nil
	})
}

func (r *OpsTaskRepository) GetTask(ctx context.Context, taskID uint64) (*model.OpsTask, error) {
	var task model.OpsTask
	if err := r.db.WithContext(ctx).First(&task, taskID).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

// GetTasks 按 id 集合批量取回任务；缺失的 id 不在返回值里。
func (r *OpsTaskRepository) GetTasks(ctx context.Context, taskIDs []uint64) (map[uint64]*model.OpsTask, error) {
	out := make(map[uint64]*model.OpsTask, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	var tasks []*model.OpsTask
	if err := r.db.WithContext(ctx).Where("id IN ?", taskIDs).Find(&tasks).Error; err != nil {
		return nil, err
	}
	for _, task := range tasks {
		out[task.ID] = task
	}
	return out, nil
}

func (r *OpsTaskRepository) ListTasks(ctx context.Context, projectID uint64, page, pageSize int,
	status, action string, agentID uint64,
) ([]*model.OpsTask, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.OpsTask{}).Where("project_id = ?", projectID)
	if status != "" {
		query = query.Where("status = ?", status)
	}
	if action != "" {
		query = query.Where("action = ?", action)
	}
	if agentID > 0 {
		query = query.Where("id IN (?)", r.db.Model(&model.OpsTaskTarget{}).
			Select("task_id").Where("agent_id = ?", agentID))
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var tasks []*model.OpsTask
	err := query.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&tasks).Error
	return tasks, total, err
}

func (r *OpsTaskRepository) ListTargets(ctx context.Context, taskID uint64) ([]*model.OpsTaskTarget, error) {
	var targets []*model.OpsTaskTarget
	err := r.db.WithContext(ctx).Where("task_id = ?", taskID).Order("id ASC").Find(&targets).Error
	return targets, err
}

func (r *OpsTaskRepository) GetTarget(ctx context.Context, targetID uint64) (*model.OpsTaskTarget, error) {
	var target model.OpsTaskTarget
	if err := r.db.WithContext(ctx).First(&target, targetID).Error; err != nil {
		return nil, err
	}
	return &target, nil
}

func (r *OpsTaskRepository) UpdateTask(ctx context.Context, taskID uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.OpsTask{}).Where("id = ?", taskID).Updates(fields).Error
}

// LeaseTargets 原子领取某 agent 的 pending 目标（issue #99 重构）：
//
// SELECT 放在事务外——节点没有待办任务时（空闲拉取的绝大多数）只发一条
// 纯读查询，零写锁获取。此前整个流程包在 _txlock=immediate 事务里，每个
// 空闲节点每 10 秒抢一次全局写锁（1000 节点 = 100 次/秒的无谓写锁）。查到
// 待办才开事务，事务里只保留逐条 CAS UPDATE（WHERE id = ? AND
// status = 'pending'）——领取的正确性依赖条件更新本身，不依赖事务内的读，
// 与 agent 并发领取的竞态由 CAS 的 RowsAffected 判定，语义与原实现一致。
func (r *OpsTaskRepository) LeaseTargets(ctx context.Context, agentID uint64, limit int,
	now time.Time,
) ([]*model.OpsTaskTarget, error) {
	var candidates []*model.OpsTaskTarget
	if err := r.db.WithContext(ctx).
		Where("agent_id = ? AND status = ?", agentID, model.OpsTargetPending).
		Order("id ASC").Limit(limit).Find(&candidates).Error; err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	var leased []*model.OpsTaskTarget
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, target := range candidates {
			result := tx.Model(&model.OpsTaskTarget{}).
				Where("id = ? AND status = ?", target.ID, model.OpsTargetPending).
				Updates(map[string]any{"status": model.OpsTargetSent, "leased_at": now, "updated_at": now})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				target.Status = model.OpsTargetSent
				target.LeasedAt = &now
				leased = append(leased, target)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return leased, nil
}

func (r *OpsTaskRepository) MarkTarget(ctx context.Context, targetID uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.OpsTaskTarget{}).Where("id = ?", targetID).Updates(fields).Error
}

// ReconcileTarget 不覆盖在节点状态查询期间已到达的回执。调用方以更新后的实际状态为准。
func (r *OpsTaskRepository) ReconcileTarget(ctx context.Context, targetID uint64, previous string, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.OpsTaskTarget{}).
		Where("id = ? AND status = ?", targetID, previous).Updates(fields).Error
}

// TargetCounts 返回任务各状态数量。
func (r *OpsTaskRepository) TargetCounts(ctx context.Context, taskID uint64) (map[string]int64, error) {
	type row struct {
		Status string
		Total  int64
	}
	var rows []row
	if err := r.db.WithContext(ctx).Model(&model.OpsTaskTarget{}).
		Select("status, COUNT(*) AS total").Where("task_id = ?", taskID).
		Group("status").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, item := range rows {
		out[item.Status] = item.Total
	}
	return out, nil
}

// CancelTask 取消任务中未完成的 target。
func (r *OpsTaskRepository) CancelTask(ctx context.Context, taskID uint64, now time.Time) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.OpsTaskTarget{}).
			Where("task_id = ? AND status IN ?", taskID,
				[]string{model.OpsTargetPending, model.OpsTargetSent, model.OpsTargetRunning}).
			Updates(map[string]any{"status": model.OpsTargetCanceled, "finished_at": now, "updated_at": now}).Error; err != nil {
			return err
		}
		return tx.Model(&model.OpsTask{}).Where("id = ?", taskID).
			Updates(map[string]any{"status": model.OpsTaskCanceled, "finished_at": now}).Error
	})
}

// TerminalTaskStatuses 运维任务的终态集合：只有终态允许被清理。
// pending / running / unknown 和含未核实目标的任务均保留，供节点迟到回传。
var TerminalTaskStatuses = []string{
	model.OpsTaskSuccess, model.OpsTaskPartialSuccess, model.OpsTaskFailed, model.OpsTaskCanceled,
}

// TaskCleanupFilter 运维任务清理条件。
type TaskCleanupFilter struct {
	ProjectID uint64
	Statuses  []string
	Before    *time.Time
}

func (r *OpsTaskRepository) cleanupQuery(ctx context.Context, f TaskCleanupFilter) *gorm.DB {
	query := r.db.WithContext(ctx).Model(&model.OpsTask{}).
		Where("project_id = ? AND (workflow IS NULL OR workflow='')", f.ProjectID).
		Where("status IN ?", TerminalTaskStatuses)
	if len(f.Statuses) > 0 {
		query = query.Where("status IN ?", f.Statuses)
	}
	// 任务聚合状态可能尚未刷新（如取消多目标任务时仍有 unknown），以目标为准。
	query = query.Where("NOT EXISTS (SELECT 1 FROM ops_task_targets g WHERE g.task_id = ops_tasks.id AND g.status NOT IN ?)",
		[]string{model.OpsTargetSuccess, model.OpsTargetFailed, model.OpsTargetTimeout, model.OpsTargetCanceled})
	if f.Before != nil {
		query = query.Where("created_at < ?", *f.Before)
	}
	return query
}

// CountTerminalTasks 统计命中清理条件的任务数（dry-run 用）。
func (r *OpsTaskRepository) CountTerminalTasks(ctx context.Context, f TaskCleanupFilter) (int64, error) {
	var total int64
	if err := r.cleanupQuery(ctx, f).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// cleanupChunkSize 单批删除的任务数：先按批取 id，再删 target 与 task，
// 避免一次性把几万行 id 塞进 IN 条件。
const cleanupChunkSize = 500

// DeleteTerminalTasks 删除命中条件的任务及其 target，返回删除的任务数。
// 事务内先删 target 再删 task，避免留下孤儿 target。
func (r *OpsTaskRepository) DeleteTerminalTasks(ctx context.Context, f TaskCleanupFilter) (int64, error) {
	deleted := int64(0)
	for {
		var ids []uint64
		err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			repo := OpsTaskRepository{db: tx}
			if err := repo.cleanupQuery(ctx, f).Clauses(clause.Locking{Strength: "UPDATE"}).
				Order("id ASC").Limit(cleanupChunkSize).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				return nil
			}
			if err := tx.Where("task_id IN ?", ids).Delete(&model.OpsTaskTarget{}).Error; err != nil {
				return err
			}
			return tx.Where("id IN ?", ids).Delete(&model.OpsTask{}).Error
		})
		if err != nil {
			return deleted, err
		}
		deleted += int64(len(ids))
		if len(ids) < cleanupChunkSize {
			return deleted, nil
		}
	}
}

// FailureTargets 一次查回一批任务里第一个非成功 target（取 status 与 message）。
//
// 列表页此前只显示「失败」，用户必须逐个进详情才能知道原因；这里按页一次 IN 查询，
// 避免每个任务一次查询的 N+1。返回整行而不是只返回 message，是因为节点可能回一条
// 空消息，调用方需要 status 来兜底文案。
func (r *OpsTaskRepository) FailureTargets(ctx context.Context, taskIDs []uint64) (map[uint64]*model.OpsTaskTarget, error) {
	out := make(map[uint64]*model.OpsTaskTarget, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	var rows []*model.OpsTaskTarget
	if err := r.db.WithContext(ctx).
		Select("id", "task_id", "status", "message").
		Where("task_id IN ?", taskIDs).
		Where("status IN ?", []string{model.OpsTargetFailed, model.OpsTargetTimeout, model.OpsTargetCanceled, model.OpsTargetUnknown}).
		Order("task_id ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if _, seen := out[row.TaskID]; seen {
			continue
		}
		out[row.TaskID] = row
	}
	return out, nil
}

// ListUnconvergedTasks 找出「target 已全部终态、但任务状态仍非终态」的任务。
//
// 背景：ReapLeased（已下发未回传转 timeout）与 ReapUnclaimed（从未领取转 timeout）
// 都会改 target 状态，但任务聚合状态要另有人刷新。此前只在 ReapUnclaimed 分支里
// 刷新任务状态，于是「已下发→租约超时」这条路径上的任务会永久停在 pending：
// target 全是 timeout 了，控制台却一直显示「等待执行」，且清理接口只删终态，
// 这类任务既不动也删不掉。这里按「target 全终态但 task 非终态」兜底收敛。
func (r *OpsTaskRepository) ListUnconvergedTasks(ctx context.Context, limit int) ([]uint64, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var ids []uint64
	err := r.db.WithContext(ctx).Model(&model.OpsTask{}).
		Where("status IN ?", []string{model.OpsTaskPending, model.OpsTaskRunning}).
		Where("EXISTS (SELECT 1 FROM ops_task_targets g WHERE g.task_id = ops_tasks.id)").
		Where("NOT EXISTS (SELECT 1 FROM ops_task_targets g WHERE g.task_id = ops_tasks.id AND g.status IN ?)",
			[]string{model.OpsTargetPending, model.OpsTargetSent, model.OpsTargetRunning}).
		Order("id ASC").Limit(limit).Pluck("id", &ids).Error
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// ReapLeased 把租约超时仍未回传的 target 置为 unknown（issue #3）。
//
// target 已下发/执行中，节点可能已经执行成功并产生副作用，控制面只是
// 丢了回执——记 unknown（重试前必须先对账），不记 timeout（等价于断言
// 失败）。迟到回传仍可经 Report 收敛为真实终态。
// 未领取型超时（pending → timeout）走 ReapUnclaimed，语义不变。
func (r *OpsTaskRepository) ReapLeased(ctx context.Context, cutoff time.Time, now time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Model(&model.OpsTaskTarget{}).
		Where("status IN ? AND leased_at < ?", []string{model.OpsTargetSent, model.OpsTargetRunning}, cutoff).
		Updates(map[string]any{
			"status":      model.OpsTargetUnknown,
			"message":     OpsTargetUnknownMessage,
			"finished_at": now, "updated_at": now,
		})
	return result.RowsAffected, result.Error
}

// OpsTargetUnknownMessage 写进 unknown target 的 message，说明结果未知与对账要求。
const OpsTargetUnknownMessage = "控制面超时：节点已领取但未收到回传，执行结果未知（重试前必须先对账）"

// ReapUnclaimedTimeoutMessage 写进 target.message，让控制台能说明超时原因。
const ReapUnclaimedTimeoutMessage = "agent 未在超时内领取任务（可能离线，或未开启 control_plane.enable_ops）"

// 节点被删除后写进 target.message 的原因：节点已不存在，必须讲清楚
// 「不会再执行」还是「已领取但结果未知」，而不是等租约到期后报一句
// 「节点可能离线或未开启开关」——后者会让人去查网络，实际节点早被删了。
const (
	FinalizeAgentTargetsTimeoutMessage = "节点已删除，该目标从未被领取（不会执行）"
	FinalizeAgentTargetsUnknownMessage = "节点已删除且目标已被领取，执行结果未知（重试前先对账）"
)

// FinalizeAgentTargets 收尾某节点的在途 target（pending / sent / running）。
//
// 节点删除后这些 target 永远等不到领取或回执：不收尾就要等 10 分钟租约到期，
// 被 ReapUnclaimed/ReapLeased 打上误导性原因（「节点可能离线或未开启开关」），
// 任务还会继续挂在「等待执行 / 执行中」，而重试只会得到 404（agen not found）。
// 返回受影响的任务 id，供调用方刷新任务聚合状态。
func (r *OpsTaskRepository) FinalizeAgentTargets(ctx context.Context, agentID uint64, now time.Time) ([]uint64, error) {
	var taskIDs []uint64
	seen := make(map[uint64]struct{})
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var targets []*model.OpsTaskTarget
		if err := tx.Where("agent_id = ? AND status IN ?", agentID,
			[]string{model.OpsTargetPending, model.OpsTargetSent, model.OpsTargetRunning}).
			Order("id ASC").Find(&targets).Error; err != nil {
			return err
		}
		for _, target := range targets {
			fields := map[string]any{"finished_at": now, "updated_at": now}
			if target.Status == model.OpsTargetPending {
				// 从未领取：不可能有副作用，收敛成 timeout（与 ReapUnclaimed 同口径）。
				fields["status"] = model.OpsTargetTimeout
				fields["message"] = FinalizeAgentTargetsTimeoutMessage
			} else {
				// 已下发/执行中：节点可能已经跑过，只能记 unknown 待对账。
				fields["status"] = model.OpsTargetUnknown
				fields["message"] = FinalizeAgentTargetsUnknownMessage
			}
			result := tx.Model(&model.OpsTaskTarget{}).
				Where("id = ? AND status = ?", target.ID, target.Status).
				Updates(fields)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				continue
			}
			if _, ok := seen[target.TaskID]; !ok {
				seen[target.TaskID] = struct{}{}
				taskIDs = append(taskIDs, target.TaskID)
			}
		}
		return nil
	})
	return taskIDs, err
}

// ReapUnclaimed 把创建后超时仍未被任何 agent 领取（status=pending）的 target 置为 timeout。
//
// ReapLeased 只覆盖「已经下发、等待回传」的 target；一旦 agent 离线或关闭任务轮询，
// 控制面下发的 target 会永远停在 pending，任务也就永远显示「等待执行」。
// 这里补上未领取超时，并返回受影响的任务 id，供调用方刷新任务聚合状态。
func (r *OpsTaskRepository) ReapUnclaimed(ctx context.Context, cutoff time.Time, now time.Time) ([]uint64, error) {
	var taskIDs []uint64
	seen := make(map[uint64]struct{})
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var targets []*model.OpsTaskTarget
		if err := tx.Where("status = ? AND created_at < ?", model.OpsTargetPending, cutoff).
			Order("id ASC").Find(&targets).Error; err != nil {
			return err
		}
		for _, target := range targets {
			// 逐条 CAS 更新，避免与 agent 并发领取时把刚领走的 target 判成超时。
			result := tx.Model(&model.OpsTaskTarget{}).
				Where("id = ? AND status = ?", target.ID, model.OpsTargetPending).
				Updates(map[string]any{
					"status": model.OpsTargetTimeout, "message": ReapUnclaimedTimeoutMessage,
					"finished_at": now, "updated_at": now,
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				if _, ok := seen[target.TaskID]; !ok {
					seen[target.TaskID] = struct{}{}
					taskIDs = append(taskIDs, target.TaskID)
				}
			}
		}
		return nil
	})
	return taskIDs, err
}

// Cancellation of a leased side effect cannot assert that it did not run.
func (r *OpsTaskRepository) CancelWorkflow(ctx context.Context, id uint64, now time.Time) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.OpsTaskTarget{}).Where("task_id=? AND status=?", id, model.OpsTargetPending).
			Updates(map[string]any{"status": model.OpsTargetCanceled, "finished_at": now, "updated_at": now}).Error; err != nil {
			return err
		}
		return tx.Model(&model.OpsTaskTarget{}).Where("task_id=? AND status IN ?", id, []string{model.OpsTargetSent, model.OpsTargetRunning}).
			Updates(map[string]any{"status": model.OpsTargetUnknown, "message": "canceled after lease; reconcile before retry", "finished_at": now, "updated_at": now}).Error
	})
}
func (r *OpsTaskRepository) RecordWorkflowResult(ctx context.Context, id, agentID uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.OpsTaskTarget{}).Where("id=? AND agent_id=? AND status IN ?", id, agentID, []string{model.OpsTargetSent, model.OpsTargetRunning, model.OpsTargetUnknown}).Updates(fields).Error
}
