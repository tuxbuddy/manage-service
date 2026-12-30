package dao

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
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
	page, pageSize = paging.Normalize(page, pageSize, 20, 100)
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

// ListSubscriptionFilters 仅取匹配所需字段。整轮巡检复用本轮快照，不缓存密钥和地址。
func (r *EventRepository) ListSubscriptionFilters(ctx context.Context) ([]*model.EventSubscription, error) {
	var rows []*model.EventSubscription
	err := r.db.WithContext(ctx).Select("id, project_id, event_types, created_at, updated_at").Where("enabled = ?", true).Order("id ASC").Find(&rows).Error
	return rows, err
}

// DeliveryKey 只用于补查已入队的终态，不读取消息体或订阅地址。
type DeliveryKey struct {
	EventID        string
	SubscriptionID uint64
}

// DeliveryKeys 在同一页内一次核对所有订阅，任意状态的回执都排除。
// 与并发巡检器竞争的最后一道检查仍是投递表唯一键。
func (r *EventRepository) DeliveryKeys(ctx context.Context, ids []string) (map[DeliveryKey]struct{}, error) {
	var stored []DeliveryKey
	if len(ids) > 0 {
		if err := r.db.WithContext(ctx).Model(&model.EventDelivery{}).Select("event_id, subscription_id").
			Where("event_id IN ?", ids).Find(&stored).Error; err != nil {
			return nil, err
		}
	}
	seen := make(map[DeliveryKey]struct{}, len(stored))
	for _, key := range stored {
		seen[key] = struct{}{}
	}
	return seen, nil
}

// InsertDeliveryBatch 原子保存一批投递记录。已有唯一键不改变历史状态。
// 调用方若已在节点迁移事务内，复用其事务，禁止在提交前投递 HTTP。
func (r *EventRepository) InsertDeliveryBatch(ctx context.Context, rows []model.EventDelivery) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "event_id"}, {Name: "subscription_id"}},
		DoNothing: true,
	}).CreateInBatches(&rows, 40).Error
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

// ClaimDelivery 原子抢占一条到期待投递行：仅当仍为 pending 且已到点
// （next_attempt_at <= now）时把 next_attempt_at 推后 lease，成功返回 true。
// 多副本并发投递同一行时只有一个副本能抢到，避免重复 Webhook POST；
// 持有者崩溃时租约到期后其他副本可自动接管重试（at-least-once）。
func (r *EventRepository) ClaimDelivery(ctx context.Context, id uint64, now time.Time,
	lease time.Duration,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.EventDelivery{}).
		Where("id = ? AND status = ? AND next_attempt_at <= ?", id, model.EventDeliveryPending, now).
		Updates(map[string]any{"next_attempt_at": now.Add(lease), "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

// RetryDelivery 管理员重试投递：仅未送达（delivered 以外）的行可复活为
// pending 并清零尝试次数。条件更新兜底「读取后、写入前已被 dispatcher 送达」
// 的竞态：不把 delivered 覆盖回 pending，避免同一事件被重复 Webhook 投递。
func (r *EventRepository) RetryDelivery(ctx context.Context, id uint64, now time.Time) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.EventDelivery{}).
		Where("id = ? AND status <> ?", id, model.EventDeliveryDelivered).
		Updates(map[string]any{
			"status": model.EventDeliveryPending, "attempts": 0,
			"next_attempt_at": now, "updated_at": now,
		})
	return res.RowsAffected == 1, res.Error
}

// ListPresenceStates 返回全部节点在线状态持久化行（按 agent_id 索引）。
func (r *EventRepository) ListPresenceStates(ctx context.Context) (map[uint64]*model.AgentPresenceState, error) {
	var rows []*model.AgentPresenceState
	if err := r.db.WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint64]*model.AgentPresenceState, len(rows))
	for _, row := range rows {
		out[row.AgentID] = row
	}
	return out, nil
}

// EnsurePresenceState 为一轮巡检中首次出现的节点建立持久化状态行；已存在则
// 原样返回（不覆盖、不推进 seq）。多个副本并发初始化同一节点时由主键冲突
// 收敛到同一行，避免旧实现「按当前状态覆盖」吞掉另一副本刚记录的迁移。
func (r *EventRepository) EnsurePresenceState(ctx context.Context, agentID uint64,
	online bool, now time.Time,
) (*model.AgentPresenceState, error) {
	row := &model.AgentPresenceState{AgentID: agentID, Online: online, Seq: 0, UpdatedAt: now}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "agent_id"}},
		DoNothing: true,
	}).Create(row).Error; err != nil {
		return nil, err
	}
	var out model.AgentPresenceState
	if err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).First(&out).Error; err != nil {
		return nil, err
	}
	return &out, nil
}

// RecordPresenceTransition 原子记录一次在线状态迁移并返回该迁移的全局 seq。
// 先在事务内锁定并核对巡检时的心跳，再以 (online, seq) 为版本：只有仍处于 expectedOnline/expectedSeq 的副本
// 能把状态推进到 online 并 seq+1；陈旧副本（两次迁移后持旧快照）会失败，
// 不会把状态"复活"。返回当前持久化状态 (seq, curOnline, applied)：
//   - applied=true：本副本完成迁移，seq 为新序号；
//   - applied=false 且 curOnline==online && seq==expectedSeq+1：其他副本刚完成
//     同一次迁移，调用方可用同一 seq 生成同一确定性 event_id（本地 SSE 仍可见）；
//   - 其余情况：状态已被推进到更晚，调用方应采纳当前状态而不发陈旧事件。
func (r *EventRepository) RecordPresenceTransition(ctx context.Context, observed AgentPresence,
	expectedOnline bool, expectedSeq uint64, online bool, now time.Time,
) (seq uint64, curOnline bool, applied bool, err error) {
	return r.RecordPresenceWithDelivery(ctx, observed, expectedOnline, expectedSeq, online, now, nil)
}

// RecordPresenceWithDelivery 只有成功推进序号的事务写入所有命中订阅。
// 任意写入失败会回滚状态，下一轮仍可看到未提交的迁移。
func (r *EventRepository) RecordPresenceWithDelivery(ctx context.Context, observed AgentPresence,
	expectedOnline bool, expectedSeq uint64, online bool, now time.Time,
	persist func(*EventRepository, uint64) error,
) (seq uint64, curOnline bool, applied bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 仅候选迁移需要锁行。SQLite 使用 immediate 事务，PG/MySQL 使用 FOR UPDATE。
		var agent model.Agent
		check := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "last_seen_at", "project_id", "hostname").Where("id = ?", observed.ID).Find(&agent)
		if check.Error != nil {
			return check.Error
		}
		if check.RowsAffected == 1 && agent.LastSeenAt.Equal(observed.LastSeenAt) &&
			(persist == nil || (agent.ProjectID == observed.ProjectID && agent.Hostname == observed.Hostname)) {
			res := tx.Model(&model.AgentPresenceState{}).
				Where("agent_id = ? AND online = ? AND seq = ?", observed.ID, expectedOnline, expectedSeq).
				Updates(map[string]any{
					"online":     online,
					"seq":        gorm.Expr("seq + 1"),
					"updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			applied = res.RowsAffected == 1
		}
		var row model.AgentPresenceState
		if err := tx.Where("agent_id = ?", observed.ID).First(&row).Error; err != nil {
			return err
		}
		seq = row.Seq
		curOnline = row.Online
		if applied && persist != nil {
			return persist(&EventRepository{db: tx}, seq)
		}
		return nil
	})
	if err != nil {
		return 0, false, false, err
	}
	return seq, curOnline, applied, nil
}

// ListDeliveries 分页查询投递记录（status / event_type 过滤，失败列表用）。
func (r *EventRepository) ListDeliveries(ctx context.Context, page, pageSize int,
	status, eventType string,
) ([]*model.EventDelivery, int64, error) {
	page, pageSize = paging.Normalize(page, pageSize, 20, 100)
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

// TerminalWindow 限定单轮扫描的时间范围。使用主键游标以遍历同一时间戳的所有行。
// 只读取本轮开始前已进入终态的记录，窗口内的新写入由下轮重新查找。
type TerminalWindow struct {
	Since, Through time.Time
	AfterID        uint64
}

const TerminalPageSize = 500

func (p TerminalWindow) page(q *gorm.DB, stamp string) *gorm.DB {
	return q.Where(stamp+" > ? AND "+stamp+" <= ? AND id > ?", p.Since, p.Through, p.AfterID).
		Order("id ASC").Limit(TerminalPageSize)
}

// ListTerminalCommandActions 取进入终态的命令执行记录（updated_at 水位之后）。
func (r *EventRepository) ListTerminalCommandActions(ctx context.Context,
	window TerminalWindow,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := window.page(r.db.WithContext(ctx).Model(&model.CommandAction{}), "updated_at").
		Select("id, project_id, status, batch_id AS ref, attempt_id AS attempt, agent_id, agent_hostname AS hostname, command_title AS title, updated_at AS changed_at").
		Where("status IN ?",
			[]string{model.CommandActionSuccess, model.CommandActionFailed, model.CommandActionTimeout}).
		Find(&rows).Error
	return rows, err
}

// ListTerminalOpsTasks 取进入终态的运维任务（ops_tasks 无 updated_at，
// 用 finished_at 作水位——只在进入终态时写入一次）。
func (r *EventRepository) ListTerminalOpsTasks(ctx context.Context,
	window TerminalWindow,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := window.page(r.db.WithContext(ctx).Model(&model.OpsTask{}), "finished_at").
		Select("id, project_id, status, attempt_id AS attempt, finished_at AS changed_at").
		Where("status IN ?",
			[]string{model.OpsTaskSuccess, model.OpsTaskPartialSuccess, model.OpsTaskFailed,
				model.OpsTaskCanceled, model.OpsTaskUnknown}).
		Find(&rows).Error
	return rows, err
}

// ListTerminalDiagnosisTasks 取进入终态的内核诊断任务。
func (r *EventRepository) ListTerminalDiagnosisTasks(ctx context.Context,
	window TerminalWindow,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := window.page(r.db.WithContext(ctx).Model(&model.DiagnosisTask{}), "updated_at").
		Select("id, project_id, status, updated_at AS changed_at").
		Where("status IN ?",
			[]string{model.DiagnosisTaskSucceeded, model.DiagnosisTaskFailed,
				model.DiagnosisTaskCanceled, model.DiagnosisTaskUnknown}).
		Find(&rows).Error
	return rows, err
}

// ListTerminalRepositoryTasks 取进入终态的仓库任务
// （repository_tasks 无 updated_at，用 finished_at 作水位）。
func (r *EventRepository) ListTerminalRepositoryTasks(ctx context.Context,
	window TerminalWindow,
) ([]TerminalRow, error) {
	var rows []TerminalRow
	err := window.page(r.db.WithContext(ctx).Model(&model.RepositoryTask{}), "finished_at").
		Select("id, project_id, status, type, finished_at AS changed_at").
		Where("status IN ?",
			[]string{model.TaskStatusSuccess, model.TaskStatusPartial, model.TaskStatusFailed,
				model.TaskStatusCanceled}).
		Find(&rows).Error
	return rows, err
}

// ListUserProjectIDs 返回用户作为成员的项目 ID 集合（SSE 项目级过滤用）。
func (r *EventRepository) ListUserProjectIDs(ctx context.Context, userID uint64) ([]uint64, error) {
	var ids []uint64
	err := r.db.WithContext(ctx).Model(&model.ProjectMember{}).
		Where("user_id = ?", userID).Pluck("project_id", &ids).Error
	return ids, err
}
