package dao

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// EventRepository 事件订阅、投递记录与 watcher 侧跨域查询（issue #18）。
// 跨域查询（agents / command_actions / ...）集中在此：事件面只需要
// 窄投影列，不值得为每个域的仓储加方法。
type EventRepository struct {
	db *gorm.DB
}

// NewEventRepository 构造仓储（依赖全局 DB，须在 db.Init 之后）。
func NewEventRepository() *EventRepository {
	return &EventRepository{db: db.GetDB()}
}

// ---- 订阅 ----

// CreateSubscription 落库订阅。
func (r *EventRepository) CreateSubscription(ctx context.Context, sub *model.EventSubscription) error {
	return r.db.WithContext(ctx).Create(sub).Error
}

// GetSubscription 按主键取订阅。
func (r *EventRepository) GetSubscription(ctx context.Context, id uint64) (*model.EventSubscription, error) {
	var sub model.EventSubscription
	if err := r.db.WithContext(ctx).First(&sub, id).Error; err != nil {
		return nil, err
	}
	return &sub, nil
}

// ListSubscriptions 列出订阅（超管面；按创建倒序）。
func (r *EventRepository) ListSubscriptions(ctx context.Context, page, pageSize int,
) ([]*model.EventSubscription, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.EventSubscription{})
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.EventSubscription
	if err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// DeleteSubscription 删除订阅（投递记录保留作审计）。
func (r *EventRepository) DeleteSubscription(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Where("id = ?", id).Delete(&model.EventSubscription{}).Error
}

// ListEnabledSubscriptions 取启用中的订阅（enqueue 热路径全量取回，
// 匹配在内存做——订阅量级为个位数到几十，不值得按类型建索引）。
func (r *EventRepository) ListEnabledSubscriptions(ctx context.Context) ([]*model.EventSubscription, error) {
	var rows []*model.EventSubscription
	if err := r.db.WithContext(ctx).Where("enabled = ?", true).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ---- 投递记录 ----

// InsertDeliveryIfAbsent 按 (event_id, subscription_id) 幂等插入投递行；
// 已存在（事件重放）返回 created=false，不改已有行。
func (r *EventRepository) InsertDeliveryIfAbsent(ctx context.Context,
	delivery *model.EventDelivery,
) (created bool, err error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "event_id"}, {Name: "subscription_id"}},
		DoNothing: true,
	}).Create(delivery)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// GetDelivery 按主键取投递行。
func (r *EventRepository) GetDelivery(ctx context.Context, id uint64) (*model.EventDelivery, error) {
	var row model.EventDelivery
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ListDueDeliveries 取到期待投递的行（pending 且 next_attempt_at <= now）。
func (r *EventRepository) ListDueDeliveries(ctx context.Context, now time.Time,
	limit int,
) ([]*model.EventDelivery, error) {
	var rows []*model.EventDelivery
	if err := r.db.WithContext(ctx).
		Where("status = ? AND next_attempt_at <= ?", model.EventDeliveryPending, now).
		Order("next_attempt_at ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// UpdateDelivery 按主键更新投递行指定列。
func (r *EventRepository) UpdateDelivery(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.EventDelivery{}).
		Where("id = ?", id).Updates(fields).Error
}

// ListDeliveries 分页查询投递记录（status / event_type 过滤，失败列表用）。
func (r *EventRepository) ListDeliveries(ctx context.Context, page, pageSize int,
	status, eventType string,
) ([]*model.EventDelivery, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.EventDelivery{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if eventType != "" {
		q = q.Where("event_type = ?", eventType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.EventDelivery
	if err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// ---- watcher 侧跨域窄投影 ----

// AgentPresence 节点在线状态巡检所需的窄投影。
type AgentPresence struct {
	ID         uint64
	ProjectID  uint64
	Hostname   string
	LastSeenAt time.Time
}

// ListAgentPresence 列出节点（id / 项目 / 主机名 / 最近心跳）。
func (r *EventRepository) ListAgentPresence(ctx context.Context) ([]AgentPresence, error) {
	var rows []AgentPresence
	err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("id, project_id, hostname, last_seen_at").Find(&rows).Error
	return rows, err
}

// TerminalRow 任务终态巡检的统一窄投影（四类任务表同构查询结果）。
type TerminalRow struct {
	ID        uint64
	ProjectID uint64
	Status    string
	// Ref 第二标识：command 为 batch_id（同 batch 多节点共用一个事件键）。
	Ref       string
	Type      string // 仓库任务类型（sync/publish/...），其余表为空
	Attempt   int
	AgentID   uint64
	Hostname  string
	Title     string
	ChangedAt time.Time
}

// ListTerminalCommandActions 取进入终态的命令执行记录（updated_at 水位之后）。
func (r *EventRepository) ListTerminalCommandActions(ctx context.Context,
	since time.Time,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := r.db.WithContext(ctx).Model(&model.CommandAction{}).
		Select("id, project_id, status, batch_id, attempt_id, agent_id, agent_hostname, command_title, updated_at AS changed_at").
		Where("updated_at > ? AND status IN ?", since,
			[]string{model.CommandActionSuccess, model.CommandActionFailed, model.CommandActionTimeout}).
		Order("updated_at ASC").Limit(500).Find(&rows).Error
	return rows, err
}

// ListTerminalOpsTasks 取进入终态的运维任务（ops_tasks 无 updated_at，
// 用 finished_at 作水位——只在进入终态时写入一次）。
func (r *EventRepository) ListTerminalOpsTasks(ctx context.Context,
	since time.Time,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := r.db.WithContext(ctx).Model(&model.OpsTask{}).
		Select("id, project_id, status, attempt_id, finished_at AS changed_at").
		Where("finished_at IS NOT NULL AND finished_at > ? AND status IN ?", since,
			[]string{model.OpsTaskSuccess, model.OpsTaskPartialSuccess, model.OpsTaskFailed,
				model.OpsTaskCanceled, model.OpsTaskUnknown}).
		Order("finished_at ASC").Limit(500).Find(&rows).Error
	return rows, err
}

// ListTerminalDiagnosisTasks 取进入终态的内核诊断任务。
func (r *EventRepository) ListTerminalDiagnosisTasks(ctx context.Context,
	since time.Time,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := r.db.WithContext(ctx).Model(&model.DiagnosisTask{}).
		Select("id, project_id, status, updated_at AS changed_at").
		Where("updated_at > ? AND status IN ?", since,
			[]string{model.DiagnosisTaskSucceeded, model.DiagnosisTaskFailed,
				model.DiagnosisTaskCanceled, model.DiagnosisTaskUnknown}).
		Order("updated_at ASC").Limit(500).Find(&rows).Error
	return rows, err
}

// ListTerminalRepositoryTasks 取进入终态的仓库任务
// （repository_tasks 无 updated_at，用 finished_at 作水位）。
func (r *EventRepository) ListTerminalRepositoryTasks(ctx context.Context,
	since time.Time,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := r.db.WithContext(ctx).Model(&model.RepositoryTask{}).
		Select("id, project_id, status, type, finished_at AS changed_at").
		Where("finished_at > ? AND status IN ?", since,
			[]string{model.TaskStatusSuccess, model.TaskStatusPartial, model.TaskStatusFailed,
				model.TaskStatusCanceled}).
		Order("finished_at ASC").Limit(500).Find(&rows).Error
	return rows, err
}

// ListUserProjectIDs 返回用户作为成员的项目 ID 集合（SSE 项目级过滤用）。
func (r *EventRepository) ListUserProjectIDs(ctx context.Context, userID uint64) ([]uint64, error) {
	var ids []uint64
	err := r.db.WithContext(ctx).Model(&model.ProjectMember{}).
		Where("user_id = ?", userID).Pluck("project_id", &ids).Error
	return ids, err
}
