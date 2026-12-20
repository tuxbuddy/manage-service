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
	"math/rand"
	"sync"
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

// Watcher 事件源巡检器（每个服务副本进程内一份）。
//
// 节点在线状态以持久化表 agent_presence_states 为权威：seq 作为 CAS 版本与
// 确定性 event_id 的序号，避免多副本重复 Webhook 与陈旧副本回写（ABA）。
// 本地 agentPrev/agentSeq 仅记录本副本上次观察到的状态与序号，用于给本副本
// 的 SSE 消费者补推其他副本已推进的同一次迁移。
type Watcher struct {
	bus *Bus
	cfg WatcherConfig

	// agentPrev/agentSeq 本副本上次观察到的节点在线状态与对应持久化序号。
	agentPrev map[uint64]bool
	agentSeq  map[uint64]uint64
	// watermarks 各任务表的增量水位（time.Time 零值 = 未播种）。
	taskWatermark time.Time
	// emitted 任务终态去重（进程内有界集合，issue #101）：(event_id)
	// 已发过不再发；超过 emittedMaxEntries 后按 FIFO 淘汰最旧条目。
	// event_id 本身是内容哈希——跨重启由投递表唯一索引兜底，本集合只
	// 服务「15 秒水位窗口内的重复扫描」这一短期去重，FIFO 淘汰不会造成
	// 重复事件（窗口内的条目远小于上限）。
	emitted emittedSet
}

// emittedMaxEntries 去重集合上限（issue #101：此前只增不减，随进程寿命
// 无界增长）。10000 ≫ 单轮扫描上限 500×4 表，去重语义不受影响。
const emittedMaxEntries = 10000

// emittedSet 有上界的去重集合：map 判重 + FIFO 顺序淘汰最旧条目。
// 巡检器单 goroutine 运行，加锁只为测试并发安全。
type emittedSet struct {
	mu    sync.Mutex
	set   map[string]struct{}
	order []string
}

func (e *emittedSet) add(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.set == nil {
		e.set = map[string]struct{}{}
	}
	if _, ok := e.set[id]; ok {
		return false
	}
	e.set[id] = struct{}{}
	e.order = append(e.order, id)
	for len(e.order) > emittedMaxEntries {
		delete(e.set, e.order[0])
		e.order = e.order[1:]
	}
	return true
}

func (e *emittedSet) size() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.set)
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
		agentSeq:  map[uint64]uint64{},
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
//
// 间隔加抖动（issue #101）：固定间隔会让各副本/各巡检器在同一时刻一起
// 打出四条「水位增量」查询（对齐成突发的对照组实测会把写锁排队放大），
// ±20% 抖动把多副本的扫描在时间轴上摊开。
func (w *Watcher) RunTaskWatch(ctx context.Context) {
	interval := w.cfg.TaskInterval
	jitter := interval / 5
	for {
		delay := interval - jitter/2
		if jitter > 0 {
			delay += time.Duration(rand.Int63n(int64(jitter)))
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := w.RunTaskOnce(ctx); err != nil && ctx.Err() == nil {
				logx.Warn("event task watch failed", logx.ErrKey, err)
			}
		}
	}
}

// RunAgentOnce 一轮在线状态巡检：推导 online（now - last_seen_at ≤ 阈值），
// 以持久化状态表为权威做 CAS 迁移并发布事件。
//
// 分布式口径：
//   - 首次见到某节点（无持久化行）只建基线（EnsurePresenceState，不推进 seq、
//     不发事件），多个副本并发初始化由主键冲突收敛到同一行；
//   - 持久化状态 != 当前状态时以 (online, seq) 做 CAS：只有一个副本成功
//     seq+1，其他副本若看到同一 seq 则生成同一 event_id 供本地 SSE；
//   - 若 CAS 失败且持久化状态已被推进到更晚（含 ABA），采纳当前状态、不发
//     陈旧事件，杜绝旧快照把状态"复活"。
func (w *Watcher) RunAgentOnce(ctx context.Context) error {
	repo := dao.NewEventRepository()
	// 先读状态版本，再取心跳。避免把旧心跳与另一副本刚提交的新版本拼在一起。
	states, err := repo.ListPresenceStates(ctx)
	if err != nil {
		return err
	}
	agents, err := repo.ListAgentPresence(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	seen := make(map[uint64]bool, len(agents))

	emit := func(a dao.AgentPresence, online bool, seq uint64) {
		eventType := TypeAgentOffline
		state := "offline"
		if online {
			eventType = TypeAgentOnline
			state = "online"
		}
		w.bus.Publish(Event{
			ID:        ContentEventID(eventType, "agent:"+itoa(a.ID), state, seq),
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

	for _, a := range agents {
		seen[a.ID] = true
		online := !a.LastSeenAt.IsZero() && now.Sub(a.LastSeenAt) <= w.cfg.AgentThreshold
		st, ok := states[a.ID]
		if !ok {
			// 首次见到该节点（含播种后新注册的节点）：建立持久化基线，不发事件。
			ensured, err := repo.EnsurePresenceState(ctx, a.ID, online, now)
			if err != nil {
				return err
			}
			states[a.ID] = ensured
			w.agentPrev[a.ID] = ensured.Online
			w.agentSeq[a.ID] = ensured.Seq
			continue
		}
		if st.Online == online {
			// 持久化状态已等于当前状态：若本副本此前观察到不同状态且持久化
			// 序号已由其他副本推进，则补发同一确定性事件（供本地 SSE）。
			if prev, has := w.agentPrev[a.ID]; has && prev != online && st.Seq > w.agentSeq[a.ID] {
				emit(a, online, st.Seq)
			}
			w.agentPrev[a.ID] = online
			w.agentSeq[a.ID] = st.Seq
			continue
		}
		seq, curOnline, applied, err := repo.RecordPresenceTransition(
			ctx, a, st.Online, st.Seq, online, now)
		if err != nil {
			return err
		}
		if applied || (curOnline == online && seq == st.Seq+1) {
			// applied：本副本完成迁移；否则为其他副本刚完成同一次迁移
			// （seq 恰好 +1 且目标状态一致），两副本生成同一 event_id。
			emit(a, online, seq)
			w.agentPrev[a.ID] = online
			w.agentSeq[a.ID] = seq
			continue
		}
		// 持久化状态已被推进到更晚（或发生 ABA）：采纳当前状态，不发陈旧事件。
		w.agentPrev[a.ID] = curOnline
		w.agentSeq[a.ID] = seq
	}
	for id := range w.agentPrev {
		if !seen[id] {
			delete(w.agentPrev, id)
			delete(w.agentSeq, id)
		}
	}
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
		if !w.emitted.add(id) {
			return
		}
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
