// Package toptelemetry 实现进程级 Top-K 指标序列的控制面产出面
// （manage-service#54，遥测存储设计 §1/§2.7/§7 的 Top-K 侧）。
//
// 采集面：节点侧按进程聚合的 Top 快照经 `POST /agents/:id/topk` 上报
// （契约：metric 必须带保留前缀 topk.，entries 携带 pid/comm/container
// 维度）。ebpf-sensor 既有的 top 产出（sched 唤醒/迁移、blockio 慢 IO、
// offcpu 阻塞、reclaim 站点）按本契约推送即成序列——控制面负责截断与
// 基数闸门，节点侧只管产出。
//
// 存储面：Top-K 序列落指标面 metric_samples（指标名保留前缀 topk.、
// 维度标签仅 pid/comm/container 三类），沿用指标面的 ClickHouse 镜像、
// 保留期（Metric.RetentionHours，缺省 720 小时 = 30 天，落在 §1 的
// 7–30 天区间）与选层口径（配置了 ClickHouse 走镜像面，否则关系库），
// 不新建表——见 docs/TELEMETRY_STORAGE.md §2.7。
//
// 高基数上限（§7，判据 3）：
//   - Top-N 条数上限 K（DefaultTopK = 10）：单快照超出部分截断并计数；
//   - 维度基数上限：pid 必须为正整数、comm ≤ 32 字节、container ≤ 128
//     字节，标签键仅 pid/comm/container 白名单（其余丢弃并计数）；
//   - 序列基数上限：单 agent 活跃序列数上限 + 全局序列数上限，超限
//     分别「拒绝新序列（丢弃计数）」与「按最近使用淘汰最旧序列（淘汰
//     计数）」——序列指 (agent, metric, pid, comm, container) 组合。
//
// 消费面：`GET /projects/:id/metrics/topk` 按窗口聚合排序返回 Top-K
// 进程序列（含时间桶点），与 §5 合并口径、§8 资源关联（经 agent_id
// 关联 linux.host 资源）对齐。
package toptelemetry

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"gorm.io/gorm"

	ekitmetrics "github.com/oekit/metrics"
	"github.com/oekit/pkg/stringx"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 契约常量（docs/TELEMETRY_STORAGE.md §2.7 / §7）。
const (
	// MetricPrefix 是 Top-K 指标名的保留前缀：只有带此前缀的指标才允许
	// 携带 pid/comm/container 进程维度，避免与主机级指标混流。
	MetricPrefix = "topk."
	// DefaultTopK 是单快照的 Top-N 条数上限（§7：进程级 Top-K 的
	// Top-N 上限，随本单落地确定为 10）。
	DefaultTopK = 10
	// MaxQueryK 是查询面单次返回的序列数上限（防宽窗口大 k 拖垮内存）。
	MaxQueryK = 100
	// MaxCommLen / MaxContainerLen 是维度取值长度上限（字节，超出截断）。
	MaxCommLen      = 32
	MaxContainerLen = 128
	// MaxEntriesPerSnapshot 是单快照条目上限（K 的 20 倍：允许节点侧
	// 一次多报，控制面按值降序截断到 K）。
	MaxEntriesPerSnapshot = 200
	// maxMetricNameLen 与指标面一致（metric_samples.metric size:64）。
	maxMetricNameLen = 64
	// maxQueryRows 与指标面 Aggregate 同口径（读原始点上限 10000）。
	maxQueryRows = 10000
	// DefaultMaxSeriesPerAgent / DefaultMaxSeriesGlobal 是序列基数上限
	//（§7）：单 agent 活跃序列数 / 全局活跃序列数。
	DefaultMaxSeriesPerAgent = 1000
	DefaultMaxSeriesGlobal   = 20000
)

// 丢弃/截断结果标签（取值集合有界，防标签基数爆炸）。
const (
	ResultAccepted      = "accepted"
	ResultOverK         = "over_k"
	ResultBadDimension  = "bad_dimension"
	ResultSeriesDropped = "series_dropped"
	ResultSnapshotCut   = "snapshot_truncated"
)

var (
	// topkEntries 摄取条目计数：result ∈ 上述五态，全部由代码路径写入
	//（非用户输入），标签集合有界。
	topkEntries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "topk_ingest_entries_total",
		Help: "process top-k snapshot entries by result (accepted/over_k/bad_dimension/series_dropped/snapshot_truncated)",
	}, []string{"result"})
	// topkSnapshots 快照计数：result ∈ accepted/rejected。
	topkSnapshots = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "topk_ingest_snapshots_total",
		Help: "process top-k snapshots by result (accepted/rejected)",
	}, []string{"result"})
	// topkSeriesEvicted 全局序列上限触发的淘汰次数（§7 淘汰计数）。
	topkSeriesEvicted = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "topk_series_evicted_total",
		Help: "top-k series evicted by the global series cardinality cap",
	})
	registerOnce sync.Once
)

func registerMetrics() {
	registerOnce.Do(func() {
		ekitmetrics.Registry.MustRegister(topkEntries, topkSnapshots, topkSeriesEvicted)
	})
}

// Entry 是单个进程条目（节点侧 top 条目的契约形态）。
type Entry struct {
	PID       uint32  `json:"pid"`
	Comm      string  `json:"comm"`
	Container string  `json:"container,omitempty"`
	Value     float64 `json:"value"`
}

// Snapshot 是一次进程级 Top-K 快照（上报契约）。
type Snapshot struct {
	// Metric 指标项，必须带保留前缀 topk.（如 topk.sched.wakeup_wait_ns）。
	Metric string `json:"metric"`
	// TS 观测时刻（Unix 秒）；缺省为服务端当前时间（与指标面同口径）。
	TS int64 `json:"ts,omitempty"`
	// Entries 进程条目；控制面按 Value 降序截断到 K。
	Entries []Entry `json:"entries"`
}

// IngestResult 是一次快照的摄取结果（响应体与用例断言面）。
type IngestResult struct {
	Accepted int `json:"accepted"`
	OverK    int `json:"over_k"`
	Dropped  int `json:"dropped"`
}

// seriesRegistry 是有界的活跃序列注册表（§7 序列基数上限）。
//
// 单 agent 序列数超 perAgentCap → 拒绝新序列（调用方丢弃并计数）；
// 全局序列数超 globalCap → 淘汰最近最少使用的最旧序列（淘汰计数），
// 淘汰后再放入新序列。淘汰扫描只在上限触发时执行（O(n)，n 受
// globalCap 约束），摄取热路径常态无扫描。
type seriesRegistry struct {
	mu          sync.Mutex
	perAgentCap int
	globalCap   int
	series      map[string]*seriesEntry // key: agentID|metric|pid|comm|container
	perAgent    map[uint64]int
	evicted     prometheus.Counter
}

type seriesEntry struct {
	agentID  uint64
	lastSeen time.Time
}

func newSeriesRegistry(perAgentCap, globalCap int, evicted prometheus.Counter) *seriesRegistry {
	if perAgentCap <= 0 {
		perAgentCap = DefaultMaxSeriesPerAgent
	}
	if globalCap <= 0 {
		globalCap = DefaultMaxSeriesGlobal
	}
	return &seriesRegistry{
		perAgentCap: perAgentCap,
		globalCap:   globalCap,
		series:      map[string]*seriesEntry{},
		perAgent:    map[uint64]int{},
		evicted:     evicted,
	}
}

// admit 放行一条序列（幂等：已存在的序列只刷新最近使用时刻）。
// 返回 false 表示单 agent 上限拒绝（调用方丢弃该条目并计数）。
func (r *seriesRegistry) admit(agentID uint64, seriesKey string) bool {
	key := strconv.FormatUint(agentID, 10) + "|" + seriesKey
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.series[key]; ok {
		e.lastSeen = time.Now()
		return true
	}
	if r.perAgent[agentID] >= r.perAgentCap {
		return false
	}
	// 全局上限：先淘汰最旧序列腾位（淘汰计数），再放入新序列。
	for len(r.series) >= r.globalCap {
		oldestKey := ""
		var oldest *seriesEntry
		for k, e := range r.series {
			if oldest == nil || e.lastSeen.Before(oldest.lastSeen) {
				oldestKey, oldest = k, e
			}
		}
		if oldest == nil {
			break
		}
		delete(r.series, oldestKey)
		if r.perAgent[oldest.agentID] <= 1 {
			delete(r.perAgent, oldest.agentID)
		} else {
			r.perAgent[oldest.agentID]--
		}
		if r.evicted != nil {
			r.evicted.Inc()
		}
	}
	r.series[key] = &seriesEntry{agentID: agentID, lastSeen: time.Now()}
	r.perAgent[agentID]++
	return true
}

// Service 是进程级 Top-K 序列的领域服务。
type Service struct {
	// store 是指标面的存储选层（ClickHouse 启用时读写镜像面，否则关系库）。
	// 直插 dao 会让 Top-K 永远只落关系库——与 ADR-0002 §决策 1 把进程级
	// Top-K 归给 ClickHouse 相反，且 CH 启用时两面数据分处两库。
	store    *metricsvc.Service
	agents   *dao.AgentRepository
	projects *projectsvc.Service
	reg      *seriesRegistry
}

// NewService 构造服务（序列上限取 §7 缺省值）。
func NewService() *Service {
	return NewServiceWithCaps(DefaultMaxSeriesPerAgent, DefaultMaxSeriesGlobal)
}

// NewServiceWithCaps 以显式序列上限构造（用例背书基数闸门）。
func NewServiceWithCaps(perAgentCap, globalCap int) *Service {
	registerMetrics()
	return &Service{
		store:    metricsvc.NewService(),
		agents:   dao.NewAgentRepository(),
		projects: projectsvc.NewService(),
		reg:      newSeriesRegistry(perAgentCap, globalCap, topkSeriesEvicted),
	}
}

// Ingest 摄取一次进程级 Top-K 快照：校验契约 → K 截断 → 维度闸门 →
// 序列基数闸门 → 落指标面（metric_samples，topk. 前缀 + pid/comm/
// container 标签）。
func (s *Service) Ingest(ctx context.Context, agentID uint64, snap Snapshot) (*IngestResult, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		topkSnapshots.WithLabelValues("rejected").Inc()
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if agent.Status != model.AgentStatusAllowed || !agent.AgentInstalled {
		topkSnapshots.WithLabelValues("rejected").Inc()
		return nil, apperrors.Forbidden("agent is blocked or not installed")
	}
	metric := strings.TrimSpace(snap.Metric)
	if metric == "" || len(metric) > maxMetricNameLen ||
		!strings.HasPrefix(metric, MetricPrefix) || metric == MetricPrefix {
		topkSnapshots.WithLabelValues("rejected").Inc()
		return nil, apperrors.BadRequest("metric must be a non-empty name with the " +
			MetricPrefix + " prefix (and at most 64 bytes)")
	}
	if len(snap.Entries) == 0 {
		topkSnapshots.WithLabelValues("rejected").Inc()
		return nil, apperrors.BadRequest("entries is required")
	}

	result := &IngestResult{}
	// 单快照条目上限：超出部分截断并计数（§7 单批条数口径）。
	entries := snap.Entries
	if len(entries) > MaxEntriesPerSnapshot {
		cut := len(entries) - MaxEntriesPerSnapshot
		result.Dropped += cut
		topkEntries.WithLabelValues(ResultSnapshotCut).Add(float64(cut))
		entries = entries[:MaxEntriesPerSnapshot]
	}
	// 按值降序取 Top-K（节点侧乱序上报也收敛到同一口径）。
	sorted := make([]Entry, len(entries))
	copy(sorted, entries)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Value > sorted[j].Value })
	if len(sorted) > DefaultTopK {
		result.OverK += len(sorted) - DefaultTopK
		topkEntries.WithLabelValues(ResultOverK).Add(float64(len(sorted) - DefaultTopK))
		sorted = sorted[:DefaultTopK]
	}

	now := time.Now().UTC()
	ts := now
	if snap.TS > 0 {
		ts = time.Unix(snap.TS, 0).UTC()
		// 与指标面同口径：容忍少量时钟漂移，拒绝明显未来时间。
		if ts.After(now.Add(10 * time.Minute)) {
			ts = now
		}
	}

	rows := make([]*model.MetricSample, 0, len(sorted))
	for _, entry := range sorted {
		comm := strings.TrimSpace(entry.Comm)
		if entry.PID == 0 || comm == "" {
			// 维度基数闸门：无 pid/comm 的条目不是进程维度，拒绝落库。
			result.Dropped++
			topkEntries.WithLabelValues(ResultBadDimension).Inc()
			continue
		}
		comm = truncate(comm, MaxCommLen)
		container := truncate(strings.TrimSpace(entry.Container), MaxContainerLen)
		if !s.reg.admit(agentID, seriesKeyOf(metric, entry.PID, comm, container)) {
			result.Dropped++
			topkEntries.WithLabelValues(ResultSeriesDropped).Inc()
			continue
		}
		rows = append(rows, &model.MetricSample{
			AgentID: agentID,
			Metric:  metric,
			Value:   entry.Value,
			Tags:    encodeProcessTags(entry.PID, comm, container),
			TS:      ts,
		})
	}
	if len(rows) > 0 {
		if err := s.store.InsertSamples(ctx, rows); err != nil {
			topkSnapshots.WithLabelValues("rejected").Inc()
			return nil, apperrors.Wrap(apperrors.CodeDBError, "insert top-k series failed", err)
		}
	}
	result.Accepted = len(rows)
	topkEntries.WithLabelValues(ResultAccepted).Add(float64(len(rows)))
	topkSnapshots.WithLabelValues("accepted").Inc()
	return result, nil
}

// Query 是 Top-K 查询条件（消费面）。
type Query struct {
	ProjectID uint64
	AgentID   uint64
	Metric    string
	From      time.Time
	To        time.Time
}

// Series 是一条进程级序列的窗口聚合结果。
type Series struct {
	Rank      int                     `json:"rank"`
	PID       uint32                  `json:"pid"`
	Comm      string                  `json:"comm"`
	Container string                  `json:"container,omitempty"`
	Sum       float64                 `json:"sum"`
	Avg       float64                 `json:"avg"`
	Samples   int                     `json:"samples"`
	Points    []metricsvc.SeriesPoint `json:"points"`
}

// TopK 按窗口聚合排序返回 Top-K 进程序列（按 Sum 降序，取前 k 条）。
//
// 时间桶点与指标面 Aggregate 同口径：读原始点（上限 10000，窗口内
// 最新优先）后在内存分桶；桶步长取「窗口跨度 / 100、下限 60s」，
// 保证单序列点数有界。
func (s *Service) TopK(ctx context.Context, operator *model.User, q Query, k int) ([]Series, error) {
	metric := strings.TrimSpace(q.Metric)
	if metric == "" || !strings.HasPrefix(metric, MetricPrefix) {
		return nil, apperrors.BadRequest("metric must be a top-k metric with the " +
			MetricPrefix + " prefix")
	}
	if _, err := s.projects.Get(ctx, operator, q.ProjectID); err != nil {
		return nil, err
	}
	if q.AgentID > 0 {
		agent, err := s.agents.GetByID(ctx, q.AgentID)
		if err != nil {
			return nil, apperrors.NotFound("agent not found")
		}
		if agent.ProjectID != q.ProjectID {
			return nil, apperrors.BadRequest("agent does not belong to the project")
		}
	}
	if k <= 0 {
		k = DefaultTopK
	}
	if k > MaxQueryK {
		k = MaxQueryK
	}
	// 时间窗统一到 UTC：指标面行的 ts 以 UTC 存储，驱动按传入时区格式化
	// 比较串，本地时区窗口会与存储值错位（查询静默为空）。
	rows, err := s.store.QuerySamples(ctx, q.ProjectID, q.AgentID, metric,
		q.From.UTC(), q.To.UTC(), maxQueryRows)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query top-k series failed", err)
	}
	if len(rows) == 0 {
		return []Series{}, nil
	}

	minTS, maxTS := rows[0].TS, rows[0].TS
	for _, row := range rows {
		if row.TS.Before(minTS) {
			minTS = row.TS
		}
		if row.TS.After(maxTS) {
			maxTS = row.TS
		}
	}
	step := queryStep(maxTS.Sub(minTS))

	// 按 (pid, comm, container) 归组：合计量与时间桶点一次算出；
	// 标签解析失败的行跳过（不混入进程序列）。
	type group struct {
		series  Series
		buckets map[int64][]float64
	}
	groups := map[string]*group{}
	order := []string{}
	for _, row := range rows {
		pid, comm, container, ok := parseProcessTags(row.Tags)
		if !ok {
			continue
		}
		key := fmt.Sprintf("%d|%s|%s", pid, comm, container)
		g, exists := groups[key]
		if !exists {
			g = &group{buckets: map[int64][]float64{}}
			groups[key] = g
			order = append(order, key)
		}
		g.series.PID = pid
		g.series.Comm = comm
		g.series.Container = container
		g.series.Sum += row.Value
		g.series.Samples++
		bucket := row.TS.Unix() / step * step
		g.buckets[bucket] = append(g.buckets[bucket], row.Value)
	}
	if len(groups) == 0 {
		return []Series{}, nil
	}

	out := make([]Series, 0, len(order))
	for _, key := range order {
		g := groups[key]
		g.series.Avg = g.series.Sum / float64(g.series.Samples)
		keys := make([]int64, 0, len(g.buckets))
		for bucket := range g.buckets {
			keys = append(keys, bucket)
		}
		sort.Slice(keys, func(a, b int) bool { return keys[a] < keys[b] })
		g.series.Points = make([]metricsvc.SeriesPoint, 0, len(keys))
		for _, bucket := range keys {
			values := g.buckets[bucket]
			point := metricsvc.SeriesPoint{Bucket: bucket, Count: len(values),
				Min: values[0], Max: values[0]}
			sum := 0.0
			for _, value := range values {
				sum += value
				if value < point.Min {
					point.Min = value
				}
				if value > point.Max {
					point.Max = value
				}
			}
			point.Sum = sum
			point.Avg = sum / float64(len(values))
			g.series.Points = append(g.series.Points, point)
		}
		out = append(out, g.series)
	}

	// 按窗口合计降序排名（同值按 pid/comm 稳定排序，保证可复现）。
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Sum != out[j].Sum {
			return out[i].Sum > out[j].Sum
		}
		if out[i].PID != out[j].PID {
			return out[i].PID < out[j].PID
		}
		return out[i].Comm < out[j].Comm
	})
	if len(out) > k {
		out = out[:k]
	}
	for i := range out {
		out[i].Rank = i + 1
	}
	return out, nil
}

// PurgeBefore 清理过期 Top-K 序列（与指标面同表同列：显式入口供按前缀
// 之外的整体清理与用例背书；生产周期清理走指标面 RunRetention）。
func (s *Service) PurgeBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	return s.store.PurgeBefore(ctx, cutoff)
}

// queryStep 桶步长：窗口跨度 / 100 取整、下限 60s（与 Aggregate 的
// stepSec 下限一致）。
func queryStep(span time.Duration) int64 {
	step := int64(span / 100 / time.Second)
	if step < 60 {
		step = 60
	}
	return step
}

// seriesKeyOf 组合序列键（不含 agent 维度，注册表键自带 agent 前缀）。
func seriesKeyOf(metric string, pid uint32, comm, container string) string {
	return metric + "|" + strconv.FormatUint(uint64(pid), 10) + "|" + comm + "|" + container
}

// encodeProcessTags 编码进程维度标签（k=v,k=v，与指标面 encodeTags 同格式；
// 键白名单仅 pid/comm/container，容器维度为空时省略）。
func encodeProcessTags(pid uint32, comm, container string) string {
	parts := []string{"pid=" + strconv.FormatUint(uint64(pid), 10), "comm=" + comm}
	if container != "" {
		parts = append(parts, "container="+container)
	}
	return strings.Join(parts, ",")
}

// parseProcessTags 解析进程维度标签；缺少 pid/comm 视为非进程序列。
func parseProcessTags(raw string) (uint32, string, string, bool) {
	var pid uint64
	var comm, container string
	hasPID, hasComm := false, false
	for _, pair := range strings.Split(raw, ",") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "pid":
			parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32)
			if err != nil {
				return 0, "", "", false
			}
			pid, hasPID = parsed, true
		case "comm":
			comm, hasComm = strings.TrimSpace(value), true
		case "container":
			container = strings.TrimSpace(value)
		}
	}
	if !hasPID || !hasComm || comm == "" {
		return 0, "", "", false
	}
	return uint32(pid), comm, container, true
}

// truncate 按字节截断字符串（维度长度上限）。
func truncate(s string, max int) string {
	out, _ := stringx.TruncBytes(s, max)
	return out
}
