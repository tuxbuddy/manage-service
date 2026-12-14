// watcher.go 事件源（issue #18 判据 1）：节点在线状态迁移与任务终态的
// 巡检发射器。
//
// 为什么是巡检而不是在各域 handler 里埋点：在线状态本来就是
// last_seen_at 推导值（不落库），任务终态散落在 command/ops/diagnosis/
// repository 四个域的状态机里——巡检把「状态迁移」收敛到一处，不改动
// 各域既有写路径（与 issue #13 的清单巡检同一思路）。
//
// 水位语义：首轮只播种不发事件（进程重启不重放历史）；之后按
// updated_at / finished_at 水位取增量，配合确定性 event_id 双保险去重。
package event

import (
	"context"
	"time"

	"github.com/oekit/logx"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// WatcherConfig 巡检参数（零值取缺省）。
type WatcherConfig struct {
	// AgentThreshold 节点离线阈值（与 agent 域 onlineOf 同口径）。
	AgentThreshold time.Duration
	// AgentInterval 在线状态巡检间隔。
	AgentInterval time.Duration
	// TaskInterval 任务终态巡检间隔。
	TaskInterval time.Duration
}

// 默认巡检参数。
const (
	DefaultAgentInterval = 30 * time.Second
	DefaultTaskInterval  = 15 * time.Second
	// DefaultAgentThreshold 与 conf Agent.OfflineThresholdSec 缺省一致（180s）。
	DefaultAgentThreshold = 180 * time.Second
)

// Watcher 事件源巡检器（进程内一份，状态在内存）。
type Watcher struct {
	bus    *Bus
	cfg    WatcherConfig
	seeded bool

	// agentPrev 上一轮各节点在线状态（id → online）；首轮播种。
	agentPrev map[uint64]bool
	// watermarks 各任务表的增量水位（time.Time 零值 = 未播种）。
	taskWatermark time.Time
	// emitted 任务终态去重（进程内）：(event_id) 已发过不再发。
	// event_id 本身是内容哈希——跨重启由投递表唯一索引兜底。
	emitted map[string]bool
}

// NewWatcher 构造巡检器。
func NewWatcher(bus *Bus, cfg WatcherConfig) *Watcher {
	if cfg.AgentThreshold <= 0 {
		cfg.AgentThreshold = DefaultAgentThreshold
	}
	if cfg.AgentInterval <= 0 {
		cfg.AgentInterval = DefaultAgentInterval
	}
	if cfg.TaskInterval <= 0 {
		cfg.TaskInterval = DefaultTaskInterval
	}
	return &Watcher{
		bus:       bus,
		cfg:       cfg,
		agentPrev: map[uint64]bool{},
		emitted:   map[string]bool{},
	}
}

// RunAgentWatch 常驻节点在线状态巡检。
func (w *Watcher) RunAgentWatch(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.AgentInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.RunAgentOnce(ctx); err != nil && ctx.Err() == nil {
				logx.Warn("event agent watch failed", logx.ErrKey, err)
			}
		}
	}
}

// RunTaskWatch 常驻任务终态巡检。
func (w *Watcher) RunTaskWatch(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.TaskInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.RunTaskOnce(ctx); err != nil && ctx.Err() == nil {
				logx.Warn("event task watch failed", logx.ErrKey, err)
			}
		}
	}
}

// RunAgentOnce 一轮在线状态巡检：推导 online（now - last_seen_at ≤ 阈值），
// 与上一轮对比发迁移事件。首轮只播种（进程重启不重放历史在线状态）。
func (w *Watcher) RunAgentOnce(ctx context.Context) error {
	repo := dao.NewEventRepository()
	agents, err := repo.ListAgentPresence(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	seen := make(map[uint64]bool, len(agents))
	for _, a := range agents {
		online := !a.LastSeenAt.IsZero() && now.Sub(a.LastSeenAt) <= w.cfg.AgentThreshold
		seen[a.ID] = online
		if !w.seeded {
			continue // 首轮播种
		}
		prev, ok := w.agentPrev[a.ID]
		if !ok || prev == online {
			continue
		}
		eventType := TypeAgentOffline
		if online {
			eventType = TypeAgentOnline
		}
		w.bus.Publish(Event{
			ID:        NewEventID(),
			Type:      eventType,
			ProjectID: a.ProjectID,
			Time:      now.UTC(),
			Data: map[string]any{
				"agent_id":  a.ID,
				"hostname":  a.Hostname,
				"last_seen": a.LastSeenAt.UTC().Format(time.RFC3339),
			},
		})
	}
	// 被删除的节点从状态表清理（避免残留）。
	for id := range w.agentPrev {
		if _, ok := seen[id]; !ok {
			delete(w.agentPrev, id)
		}
	}
	w.agentPrev = seen
	w.seeded = true
	return nil
}

// RunTaskOnce 一轮任务终态巡检：四张表按水位取增量，发 task.terminal.*
// 事件（内容哈希 event_id 幂等）。
//
// 水位口径：SQLite 时间比较是「无时区墙钟字符串」比较（驱动绑定剥偏移），
// 水位必须与写入侧同为 UTC——四张表的终态写入方（command/ops/diagnosis/
// repository）全部 time.Now().UTC()。
func (w *Watcher) RunTaskOnce(ctx context.Context) error {
	repo := dao.NewEventRepository()
	// 首轮播种水位：不重放启动前已终态的历史任务。
	if w.taskWatermark.IsZero() {
		w.taskWatermark = time.Now().UTC()
		return nil
	}
	since := w.taskWatermark
	// 水位推进到本轮扫描起点（UTC）：扫描窗口内完成的行下一轮必然再次
	// 命中，由 emitted 集合去重——比「推进到扫到的最大行时间」少两类坑：
	// SQLite 墙钟字符串比较的跨时区错位、SELECT 与推进之间的完成竞态。
	scanStart := time.Now().UTC()

	emit := func(eventType string, key string, row dao.TerminalRow, extra map[string]any) {
		id := ContentEventID(eventType, key, row.Status)
		if w.emitted[id] {
			return
		}
		w.emitted[id] = true
		data := map[string]any{
			"status":     row.Status,
			"project_id": row.ProjectID,
		}
		if row.AgentID != 0 {
			data["agent_id"] = row.AgentID
		}
		if row.Hostname != "" {
			data["hostname"] = row.Hostname
		}
		if row.Title != "" {
			data["title"] = row.Title
		}
		if row.Type != "" {
			data["task_type"] = row.Type
		}
		for k, v := range extra {
			data[k] = v
		}
		w.bus.Publish(Event{
			ID: id, Type: eventType, ProjectID: row.ProjectID,
			Time: row.ChangedAt.UTC(), Data: data,
		})
	}

	cmdRows, err := repo.ListTerminalCommandActions(ctx, since)
	if err != nil {
		return err
	}
	for _, row := range cmdRows {
		// 同 batch 多节点各一条 action：按 action 维度成事件（key=action id），
		// batch 维度聚合留给订阅方（事件里带 batch_id）。
		emit(TypeTerminalCommand, "action:"+itoa(row.ID), row, map[string]any{
			"action_id": row.ID, "batch_id": row.Ref, "attempt": row.Attempt,
		})
	}
	opsRows, err := repo.ListTerminalOpsTasks(ctx, since)
	if err != nil {
		return err
	}
	for _, row := range opsRows {
		emit(TypeTerminalOps, "ops:"+itoa(row.ID), row, map[string]any{"task_id": row.ID})
	}
	diagRows, err := repo.ListTerminalDiagnosisTasks(ctx, since)
	if err != nil {
		return err
	}
	for _, row := range diagRows {
		emit(TypeTerminalDiagnosis, "diagnosis:"+itoa(row.ID), row,
			map[string]any{"task_id": row.ID})
	}
	repoRows, err := repo.ListTerminalRepositoryTasks(ctx, since)
	if err != nil {
		return err
	}
	for _, row := range repoRows {
		emit(TypeTerminalRepository, "repository:"+itoa(row.ID), row,
			map[string]any{"task_id": row.ID})
	}
	w.taskWatermark = scanStart
	return nil
}

// itoa uint64 → 十进制字符串（避免 fmt 依赖面）。
func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
