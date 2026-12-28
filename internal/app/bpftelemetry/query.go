// query.go bpf 遥测的查询面：直方图分位数 / 桶分布（按时间范围 + 标签归并）
// 与内核事件列表。查询始终走关系库——ClickHouse 镜像是长期分析副本，
// 关系库摘要本身就是 ClickHouse 未启用/离线时的降级形态（issue #8 验收第 5 条）。
package bpftelemetry

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/bpfevent"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// HistogramQuery 直方图分布查询条件。
type HistogramQuery struct {
	ProjectID  uint64
	AgentID    uint64
	ResourceID string
	Kind       string
	// LabelFilters 形如 k=v 的标签过滤（AND 语义，在结果集内存匹配）。
	LabelFilters []string
	From, To     time.Time
	Limit        int
}

// window 返回查询窗口长度（To-From）；未给定时按 0 处理（由选层逻辑决定走原始层）。
func (q HistogramQuery) window() time.Duration {
	if q.To.IsZero() || q.From.IsZero() {
		return 0
	}
	return q.To.Sub(q.From)
}

// BucketPoint 是归并后的桶分布点（LE 升序；Count 为窗口内累计和）。
type BucketPoint struct {
	LE    float64 `json:"le"`
	Count uint64  `json:"count"`
}

// HistogramDistribution 是一个 kind 在窗口内的分位数 / 桶分布汇总。
type HistogramDistribution struct {
	Kind          string         `json:"kind"`
	Unit          string         `json:"unit"`
	SampleCount   int            `json:"sample_count"`
	TotalCount    uint64         `json:"total_count"`
	Sum           float64        `json:"sum"`
	Min           float64        `json:"min"`
	Max           float64        `json:"max"`
	P50           float64        `json:"p50"`
	P95           float64        `json:"p95"`
	P99           float64        `json:"p99"`
	Buckets       []BucketPoint  `json:"buckets"`
	QualityCounts map[string]int `json:"quality_counts,omitempty"`
	// Granularity 标注本次结果的数据粒度：raw=原始层、1m/5m/1h=rollup 层。
	// 长窗口查询走 rollup 层时，前端据此说明「这是降采样后的分布」。
	Granularity string `json:"granularity,omitempty"`
	// Truncated 标注本次纳入的样本数少于窗口内该 kind 的样本数（受标签过滤
	// 或行数上限影响）——结果是窗口内的子集，消费方据此判断覆盖度。
	Truncated         bool `json:"truncated,omitempty"`
	IncompleteSamples int  `json:"incomplete_samples,omitempty"`
}

// queryHistogramsFromRollup 从 rollup 层计算分布与分位。
//
// 计数按节点与边界合并，总量来自 LE = model.RollupTotalLE 的行。
// 降采样会丢失逐批标签与稀疏边界的细节，窗口边缘也可能包含相交
// 时间桶内的其他批次。告警判定使用原始批次，不使用这些近似分位数。
//
// rollup 层不含 summary 统计（min/max/sum/quality 分布），这些字段留空。
func (s *Service) queryHistogramsFromRollup(ctx context.Context, operator *model.User,
	q HistogramQuery, granularity string,
) ([]*HistogramDistribution, error) {
	agentIDs, err := s.projectAgentIDs(ctx, operator, q.ProjectID, q.AgentID)
	if err != nil {
		return nil, err
	}
	if len(agentIDs) == 0 {
		return []*HistogramDistribution{}, nil
	}
	// rollup 行按时间桶聚合，窗口与桶边界不对齐时取「与窗口相交」的桶：
	// 下界向下取整到桶起点（否则会漏掉窗口起点所在的桶），上界保持原值
	// （桶起点 <= To 即与窗口相交）。边缘桶因此可能含窗口外样本——这是
	// 降采样的固有边界效应，窗口对齐桶边界时两层口径完全一致。
	from := q.From
	if !from.IsZero() {
		from = rollupBucketStart(from, granularity)
	}
	rows, err := s.repo.ListRollupBuckets(ctx, dao.RollupFilter{
		Granularity: granularity,
		AgentIDs:    agentIDs, AgentID: q.AgentID, ResourceID: q.ResourceID,
		Kind: q.Kind, From: from, To: q.To, ByAgentAndBound: true, Limit: rollupRowLimit + 1,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query bpf histogram rollups failed", err)
	}
	if len(rows) > rollupRowLimit {
		// A partially read distribution has no reliable quantiles.
		return nil, apperrors.Conflict("直方图的节点和分桶过多，请缩小节点或指标范围")
	}
	// 节点级累计分布 → 合并（issue #46）：rollup 行是跨时间桶聚合后的
	// 计数，合并时按节点结转并补回「在该 le 处终止」的批次总量（详见 merge.go）。
	groups := map[string]map[uint64]*rollupCDF{}
	rollupCDFOf := func(kind string, agentID uint64) *rollupCDF {
		byAgent, ok := groups[kind]
		if !ok {
			byAgent = map[uint64]*rollupCDF{}
			groups[kind] = byAgent
		}
		group, ok := byAgent[agentID]
		if !ok {
			group = newRollupCDF(agentID, kind)
			byAgent[agentID] = group
		}
		return group
	}
	totals := map[string]uint64{}
	for _, row := range rows {
		group := rollupCDFOf(row.Kind, row.AgentID)
		if row.LE == model.RollupTotalLE {
			group.total += row.Count
			totals[row.Kind] += row.Count
			continue
		}
		group.add(row.LE, row.Count, row.TerminatedTotal)
	}
	merged := map[string]map[float64]uint64{}
	for kind, byAgent := range groups {
		list := make([]*rollupCDF, 0, len(byAgent))
		for _, group := range byAgent {
			list = append(list, group)
		}
		mergedCDF, _ := mergeRollupCDFs(list)
		merged[kind] = mergedCDF
	}
	out := make([]*HistogramDistribution, 0, len(merged))
	for kind, bucketsByLE := range merged {
		dist := &HistogramDistribution{Kind: kind, Granularity: granularity}
		if spec, ok := bpfevent.KindOf(kind); ok {
			dist.Unit = spec.Unit
		}
		for le, count := range bucketsByLE {
			dist.Buckets = append(dist.Buckets, BucketPoint{LE: le, Count: count})
		}
		sort.Slice(dist.Buckets, func(i, j int) bool {
			return dist.Buckets[i].LE < dist.Buckets[j].LE
		})
		dist.TotalCount = totals[kind]
		dist.P50, dist.P95, dist.P99 = quantiles(dist.Buckets, dist.TotalCount)
		out = append(out, dist)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out, nil
}

// EventQuery 内核事件列表查询条件。
type EventQuery struct {
	ProjectID  uint64
	AgentID    uint64
	ResourceID string
	Kind       string
	Severity   string
	Quality    string
	From, To   time.Time
	Limit      int
}

// projectAgentIDs 校验项目可见性并返回参与查询的节点集合（与 metric 同规则：
// 普通用户限本项目；agentID>0 时校验归属）。
func (s *Service) projectAgentIDs(ctx context.Context, operator *model.User,
	projectID, agentID uint64,
) ([]uint64, error) {
	projects := projectsvc.NewService()
	if _, err := projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if agentID > 0 {
		pid, err := s.agents.ProjectIDByID(ctx, agentID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.BadRequest("agent does not belong to the project")
			}
			return nil, apperrors.Wrap(apperrors.CodeDBError, "lookup agent project failed", err)
		}
		if pid != projectID {
			return nil, apperrors.BadRequest("agent does not belong to the project")
		}
		return []uint64{agentID}, nil
	}
	ids, err := s.agents.AgentIDsByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
	}
	return ids, nil
}

// QueryHistograms 归并窗口内的直方图摘要与逐桶行，返回按 kind 的分位数 /
// 桶分布（验收第 2 条）。kind 为空时返回全部 kind 的分布。
func (s *Service) QueryHistograms(ctx context.Context, operator *model.User, q HistogramQuery,
) ([]*HistogramDistribution, error) {
	// 存储层 rollup（issue #44）：窗口超出原始层保留期时走 rollup 层。
	// rollup 关闭时不选层——长窗口回落原始层，避免选到没有数据的层返回空结果。
	// 汇总行没有标签，带标签的查询只能使用仍留存的原始批次。
	if rollupEnabled() && len(q.LabelFilters) == 0 {
		if granularity := selectRollupGranularity(q.window(), rawRetentionHours(),
			rollupRetentionHours); granularity != "" {
			return s.queryHistogramsFromRollup(ctx, operator, q, granularity)
		}
	}
	agentIDs, err := s.projectAgentIDs(ctx, operator, q.ProjectID, q.AgentID)
	if err != nil {
		return nil, err
	}
	if len(agentIDs) == 0 {
		return []*HistogramDistribution{}, nil
	}
	limit := q.Limit
	if limit <= 0 || limit > histogramSampleCap {
		limit = histogramSampleCap
	}
	samples, err := s.repo.ListHistograms(ctx, dao.HistogramFilter{
		AgentIDs: agentIDs, AgentID: q.AgentID, ResourceID: q.ResourceID, Kind: q.Kind,
		From: q.From, To: q.To, Limit: limit,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query bpf histograms failed", err)
	}
	samples = filterByLabels(samples, q.LabelFilters)
	// 分布与分母必须同源（issue #45）：摘要取「最新 N 个」，桶按这 N 个摘要的
	// sample_id 取。原先两条查询各自截断（摘要 limit=500 倒序、桶 limit=20000
	// 正序）会落到**不同的样本集合**上——分母取最新 500 个批次的总量，分布却
	// 取最早 20000 行桶，大窗口下分位失真且分母与分布不同源。
	samples = capSamplesToBucketRows(samples, histogramBucketRowCap)
	sampleIDs := make([]uint64, 0, len(samples))
	for _, sample := range samples {
		sampleIDs = append(sampleIDs, sample.ID)
	}
	buckets, err := s.repo.ListHistogramBucketsBySamples(ctx, sampleIDs, histogramBucketRowCap)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query bpf histogram buckets failed", err)
	}
	bucketsBySample := map[uint64]map[float64]uint64{}
	for _, bucket := range buckets {
		if _, ok := bucketsBySample[bucket.SampleID]; !ok {
			bucketsBySample[bucket.SampleID] = map[float64]uint64{}
		}
		bucketsBySample[bucket.SampleID][bucket.LE] = bucket.Count
	}
	// Older versions could leave a summary without a complete set of buckets.
	// Keep the affected kind visible without counting incomplete evidence.
	byKind := map[string]*HistogramDistribution{}
	mergeable := make([]*model.BPFHistogramSample, 0, len(samples))
	for _, sample := range samples {
		dist := byKind[sample.Kind]
		if dist == nil {
			dist = &HistogramDistribution{Kind: sample.Kind, Unit: sample.Unit,
				Granularity: GranularityRaw, Buckets: []BucketPoint{}, QualityCounts: map[string]int{}}
			byKind[sample.Kind] = dist
		}
		if sample.BucketCount <= 0 || len(bucketsBySample[sample.ID]) != sample.BucketCount {
			dist.IncompleteSamples++
			continue
		}
		mergeable = append(mergeable, sample)
		dist.SampleCount++
		dist.TotalCount += sample.TotalCount
		dist.Sum += sample.Sum
		if dist.SampleCount == 1 || sample.Min < dist.Min {
			dist.Min = sample.Min
		}
		if sample.Max > dist.Max {
			dist.Max = sample.Max
		}
		dist.QualityCounts[sample.Quality]++
	}
	// 逐桶归并（issue #46）：按**样本**组装累计分布后向前结转再相加，
	// 合并曲线单调且与分母严格一致（详见 merge.go）。桶行取自被纳入的摘要
	// 行，因此标签过滤同时作用于分布与分位（口径同源）。
	samples = mergeable
	samplesByKind := map[string][]*sampleCDF{}
	for _, sample := range samples {
		samplesByKind[sample.Kind] = append(samplesByKind[sample.Kind],
			newSampleCDF(sample.ID, sample.AgentID, sample.Kind, sample.TotalCount,
				bucketsBySample[sample.ID]))
	}
	merged := map[string]map[float64]uint64{}
	for kind, group := range samplesByKind {
		mergedCDF, _, err := mergeSampleCDFs(group)
		if err != nil {
			// 桶边界与上报总量不一致 → 显式拒绝合并，不静默产出错误分位。
			return nil, apperrors.Conflict(err.Error())
		}
		merged[kind] = mergedCDF
	}
	// 截断标注（issue #45）：窗口内该 kind 的样本总数 vs 本次纳入数。
	windowCounts, err := s.repo.CountHistogramsByKind(ctx, dao.HistogramFilter{
		AgentIDs: agentIDs, AgentID: q.AgentID, ResourceID: q.ResourceID, Kind: q.Kind,
		From: q.From, To: q.To,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "count bpf histograms failed", err)
	}
	selectedCounts := map[string]int{}
	for _, sample := range samples {
		selectedCounts[sample.Kind]++
	}
	out := make([]*HistogramDistribution, 0, len(byKind))
	for _, dist := range byKind {
		for le, count := range merged[dist.Kind] {
			dist.Buckets = append(dist.Buckets, BucketPoint{LE: le, Count: count})
		}
		sort.Slice(dist.Buckets, func(i, j int) bool {
			return dist.Buckets[i].LE < dist.Buckets[j].LE
		})
		p50, p95, p99 := quantiles(dist.Buckets, dist.TotalCount)
		dist.P50, dist.P95, dist.P99 = p50, p95, p99
		dist.Truncated = windowCounts[dist.Kind] > selectedCounts[dist.Kind] || dist.IncompleteSamples > 0
		out = append(out, dist)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out, nil
}

// 直方图合并的行数上限（issue #45）：摘要行与桶行**成对**约束——
// 分布与分母必须来自同一批样本，因此先按摘要上限取「最新 N 个批次」，再按
// 桶行上限收缩，保证这 N 个批次的桶能全部装下（否则分布与分母会再次错源）。
var (
	// histogramSampleCap 单次查询纳入的批次数上限（缺省 500）。
	histogramSampleCap = 500
	// histogramBucketRowCap 单次查询合并的桶行上限（缺省 20000）。
	histogramBucketRowCap = 20000
)

// capSamplesToBucketRows 按桶行上限收缩摘要集：摘要按 observed_at DESC（最新
// 在前）返回，收缩时保留最新的那些，保证分布与分母覆盖同一批样本。
func capSamplesToBucketRows(samples []*model.BPFHistogramSample, rowCap int) []*model.BPFHistogramSample {
	if len(samples) == 0 || rowCap <= 0 {
		return samples
	}
	maxBuckets := 0
	for _, sample := range samples {
		if sample.BucketCount > maxBuckets {
			maxBuckets = sample.BucketCount
		}
	}
	if maxBuckets <= 0 {
		return samples
	}
	maxSamples := rowCap / maxBuckets
	if maxSamples <= 0 {
		maxSamples = 1
	}
	if len(samples) <= maxSamples {
		return samples
	}
	return samples[:maxSamples]
}

// targetOrder 是分位的目标序：ceil(total × q)（最近秩定义），与节点侧
// manage-agent `internal/bpfevent` 的 `HistogramSummaryOf` 同口径
// （ADR-0002 §决策 2）。
//
// 统一成具名函数是为消掉原先内联的魔数 `+0.9999999999`（组织级评审点名
// 「与节点侧 math.Ceil 写法不一致」）。实测 total 1–20000 ×
// q ∈ {0.3,0.5,0.95,0.99,0.999} 共 10 万组：旧写法、裸 `math.Ceil`、本实现
// **三者零分歧**——常用分位下 `float64(total)*q` 落在整数上是精确的，
// 差异只存在于「乘积比整数高出 1e-10 以内」的理论带宽；先吸附再 ceil 即对该
// 带宽的防御。节点侧保持裸 `math.Ceil`，在上述范围内与本实现等价。
func targetOrder(total uint64, q float64) uint64 {
	x := float64(total) * q
	if r := math.Round(x); math.Abs(x-r) < 1e-9 {
		x = r
	}
	return uint64(math.Ceil(x))
}

// quantiles 从升序累计桶计算分位数（桶上界近似，与节点侧 HistogramSummaryOf
// 同口径：目标序 = ceil(total*q)，累计计数达到目标的第一个桶上界）。
func quantiles(buckets []BucketPoint, total uint64) (float64, float64, float64) {
	if total == 0 || len(buckets) == 0 {
		return 0, 0, 0
	}
	pick := func(q float64) float64 {
		target := targetOrder(total, q)
		for _, bucket := range buckets {
			if bucket.Count >= target {
				return bucket.LE
			}
		}
		return buckets[len(buckets)-1].LE
	}
	return pick(0.50), pick(0.95), pick(0.99)
}

// filterByLabels 按标签过滤摘要行（内存匹配，结果集有界）。每个过滤器为
// k=v；值匹配同时兼容字符串/数值/布尔三种 JSON 形态。
func filterByLabels(samples []*model.BPFHistogramSample, filters []string) []*model.BPFHistogramSample {
	if len(filters) == 0 {
		return samples
	}
	parsed := make([][2]string, 0, len(filters))
	for _, filter := range filters {
		key, value, ok := strings.Cut(filter, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		parsed = append(parsed, [2]string{strings.TrimSpace(key), strings.TrimSpace(value)})
	}
	if len(parsed) == 0 {
		return samples
	}
	out := make([]*model.BPFHistogramSample, 0, len(samples))
	for _, sample := range samples {
		labels := map[string]any{}
		if sample.LabelsJSON != "" {
			_ = json.Unmarshal([]byte(sample.LabelsJSON), &labels)
		}
		match := true
		for _, kv := range parsed {
			raw, exists := labels[kv[0]]
			if !exists || !labelValueEqual(raw, kv[1]) {
				match = false
				break
			}
		}
		if match {
			out = append(out, sample)
		}
	}
	return out
}

func labelValueEqual(raw any, want string) bool {
	switch typed := raw.(type) {
	case string:
		return typed == want
	case bool:
		return (typed && want == "true") || (!typed && want == "false")
	case json.Number:
		return typed.String() == want
	case float64:
		// json.Unmarshal（无 UseNumber）路径下的数值形态。
		return strings.TrimSuffix(strconv.FormatFloat(typed, 'f', -1, 64), ".0") == want
	default:
		return false
	}
}

// QueryKernelEvents 内核事件列表（验收第 3 条：event_id 幂等去重由唯一索引
// 保证，查询面直接呈现去重后的事件流）。
func (s *Service) QueryKernelEvents(ctx context.Context, operator *model.User, q EventQuery,
) ([]*model.BPFKernelEvent, error) {
	agentIDs, err := s.projectAgentIDs(ctx, operator, q.ProjectID, q.AgentID)
	if err != nil {
		return nil, err
	}
	if len(agentIDs) == 0 {
		return []*model.BPFKernelEvent{}, nil
	}
	rows, err := s.listKernelEvents(ctx, dao.EventFilter{
		AgentIDs: agentIDs, AgentID: q.AgentID, ResourceID: q.ResourceID,
		Kind: q.Kind, Severity: q.Severity, Quality: q.Quality,
		From: q.From, To: q.To, Limit: q.Limit,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query bpf kernel events failed", err)
	}
	return rows, nil
}

// listKernelEvents 统一的事件读取分支：ClickHouse 启用时读事件主存储，
// 否则回退关系库（未启用 CH 时行为与历史完全一致）。
func (s *Service) listKernelEvents(ctx context.Context, filter dao.EventFilter) ([]*model.BPFKernelEvent, error) {
	if s.ch != nil {
		return s.ch.QueryEvents(ctx, filter)
	}
	return s.repo.ListKernelEvents(ctx, filter)
}

// Kinds 返回窗口内出现过的直方图 kind 清单（看板下拉用）。
func (s *Service) Kinds(ctx context.Context, operator *model.User, projectID uint64,
	from, to time.Time,
) ([]model.BPFHistogramSample, error) {
	agentIDs, err := s.projectAgentIDs(ctx, operator, projectID, 0)
	if err != nil {
		return nil, err
	}
	if len(agentIDs) == 0 {
		return []model.BPFHistogramSample{}, nil
	}
	return s.repo.HistogramKinds(ctx, agentIDs, from, to)
}

// ---- 控制面内部组件查询面（免用户可见性；仅供后台任务使用） ----
//
// 告警评估引擎（issue #10）是控制面后台任务：agent 集合由其按规则所属
// 项目圈定，不需要也不应该要求登录用户上下文。以下方法不得暴露到任何
// HTTP/RPC 查询 API。

// maxEvalSlices 单次评估的时间片上限（持续窗口按该值切分，控制单轮开销）。
const maxEvalSlices = 10

// AgentQuantileSlice 单个节点在单个时间片上的分位数快照。
type AgentQuantileSlice struct {
	Incomplete bool  `json:"incomplete,omitempty"`
	LastUnix   int64 `json:"last_unix,omitempty"`
	// Slice 时间片序号（0 = 最早一片）。
	Slice int     `json:"slice"`
	P50   float64 `json:"p50"`
	P95   float64 `json:"p95"`
	P99   float64 `json:"p99"`
	// TotalCount 是所有完整批次的样本总数，每个批次只计一次。
	TotalCount uint64 `json:"total_count"`
	// SampleCount 片内去重样本批次数（=0 表示该片无遥测数据）。
	SampleCount int `json:"sample_count"`
}

// AgentQuantileSeries 单个节点在窗口内全部时间片的分位数序列。
type AgentQuantileSeries struct {
	AgentID uint64               `json:"agent_id"`
	Slices  []AgentQuantileSlice `json:"slices"`
}

// histogramSlice accumulates per-interval frequencies, then derives a
// cumulative distribution once. This carries intermediate and trailing
// sparse bounds forward without double counting cumulative buckets.
type histogramSlice struct {
	AgentQuantileSlice
	unit        string
	frequencies map[float64]uint64
}

func (s *histogramSlice) add(sample dao.HistogramPart, buckets []BucketPoint) {
	if s.Incomplete {
		return
	}
	if len(buckets) == 0 || sample.BucketCount != len(buckets) || s.SampleCount > 0 && sample.Unit != s.unit ||
		sample.TotalCount > math.MaxUint64-s.TotalCount {
		s.Incomplete = true
		return
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].LE < buckets[j].LE })
	var prev uint64
	for i, b := range buckets {
		if b.Count < prev || b.Count > sample.TotalCount || i > 0 && b.LE == buckets[i-1].LE {
			s.Incomplete = true
			return
		}
		s.frequencies[b.LE] += b.Count - prev
		prev = b.Count
	}
	if prev != sample.TotalCount {
		s.Incomplete = true
		return
	}
	if prev == 0 {
		return
	}
	s.unit = sample.Unit
	s.TotalCount += sample.TotalCount
	s.SampleCount++
	s.LastUnix = max(s.LastUnix, sample.ObservedAt.Unix())
}

func (s *histogramSlice) result() AgentQuantileSlice {
	if s.Incomplete {
		return AgentQuantileSlice{Slice: s.Slice, Incomplete: true}
	}
	points := make([]BucketPoint, 0, len(s.frequencies))
	for le, count := range s.frequencies {
		points = append(points, BucketPoint{LE: le, Count: count})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].LE < points[j].LE })
	for i := 1; i < len(points); i++ {
		points[i].Count += points[i-1].Count
	}
	out := s.AgentQuantileSlice
	out.P50, out.P95, out.P99 = quantiles(points, s.TotalCount)
	return out
}

// AgentQuantileSeries 把 [from, to] 均分为 slices 个时间片，返回每个节点
// 每片的桶归并分位数（告警持续窗口判定用）。slices 会被收敛到 [1, 10]。
// 无数据的节点/时间片返回 SampleCount=0，由调用方判定证据充分性。
func (s *Service) AgentQuantileSeries(ctx context.Context, agentIDs []uint64, kind string,
	from, to time.Time, slices int,
) ([]AgentQuantileSeries, error) {
	if slices < 1 {
		slices = 1
	}
	if slices > maxEvalSlices {
		slices = maxEvalSlices
	}
	if len(agentIDs) == 0 || !from.Before(to) {
		return []AgentQuantileSeries{}, nil
	}
	span := max(time.Nanosecond, to.Sub(from)/time.Duration(slices))
	groups := make(map[uint64]map[int]*histogramSlice)
	var parent dao.HistogramPart
	var batch []BucketPoint
	flush := func() {
		if parent.SampleID == 0 {
			return
		}
		idx := max(0, min(slices-1, int(parent.ObservedAt.Sub(from)/span)))
		if groups[parent.AgentID] == nil {
			groups[parent.AgentID] = map[int]*histogramSlice{}
		}
		group := groups[parent.AgentID][idx]
		if group == nil {
			group = &histogramSlice{AgentQuantileSlice: AgentQuantileSlice{Slice: idx}, frequencies: make(map[float64]uint64)}
			groups[parent.AgentID][idx] = group
		}
		group.add(parent, batch)
		batch = batch[:0]
	}
	filter := dao.HistogramFilter{AgentIDs: agentIDs, Kind: kind, From: from, To: to, Quality: model.BPFQualityValid}
	if err := s.repo.WalkHistogramParts(ctx, filter, func(row dao.HistogramPart) {
		if row.SampleID != parent.SampleID {
			flush()
			parent = row
		}
		if row.BucketID != 0 {
			batch = append(batch, BucketPoint{LE: row.LE, Count: row.Count})
		}
	}); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query agent quantile series failed", err)
	}
	flush()
	out := make([]AgentQuantileSeries, 0, len(groups))
	for id, data := range groups {
		series := AgentQuantileSeries{AgentID: id, Slices: make([]AgentQuantileSlice, slices)}
		for i := range series.Slices {
			if g := data[i]; g != nil {
				series.Slices[i] = g.result()
			} else {
				series.Slices[i].Slice = i
			}
		}
		out = append(out, series)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].AgentID < out[b].AgentID })
	return out, nil
}

// WalkValidEvents uses the same timestamp + unique event ID cursor for the
// relational store and ClickHouse, even for a burst with identical timestamps.
func (s *Service) WalkValidEvents(ctx context.Context, ids []uint64, kind string, from, to time.Time, visit func(*model.BPFKernelEvent)) error {
	if len(ids) == 0 {
		return nil
	}
	f := dao.EventFilter{AgentIDs: ids, Kind: kind, From: from, To: to, Quality: model.BPFQualityValid, Limit: 2000, PageByEventID: true}
	for {
		rows, err := s.listKernelEvents(ctx, f)
		if err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "read event window", err)
		}
		for _, event := range rows {
			visit(event)
		}
		if len(rows) < f.Limit {
			return nil
		}
		last := rows[len(rows)-1]
		if last.EventID == "" || last.EventID == f.BeforeEventID || last.ObservedAt.IsZero() {
			return errors.New("invalid telemetry event cursor")
		}
		f.BeforeEventID, f.BeforeObservedAt = last.EventID, last.ObservedAt
	}
}

// KernelEventsForAgents 内核事件查询（告警评估引擎用）：agent 集合由调用
// 方圈定，severity 最低级别过滤在调用方内存完成（dao 只支持精确匹配）。
func (s *Service) KernelEventsForAgents(ctx context.Context, agentIDs []uint64, kind string,
	from, to time.Time, limit int,
) ([]*model.BPFKernelEvent, error) {
	if len(agentIDs) == 0 {
		return []*model.BPFKernelEvent{}, nil
	}
	if limit <= 0 || limit > 2000 {
		limit = 1000
	}
	rows, err := s.listKernelEvents(ctx, dao.EventFilter{
		AgentIDs: agentIDs, Kind: kind, From: from, To: to, Limit: limit,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query kernel events failed", err)
	}
	return rows, nil
}

// RunRetention 周期清理过期直方图 / 事件行；RetentionHours <= 0 时禁用。
func (s *Service) RunRetention(ctx context.Context, logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}) {
	hours := 720
	if conf.GlobalConfig != nil && conf.GlobalConfig.BPFTelemetry.RetentionHours >= 0 {
		hours = conf.GlobalConfig.BPFTelemetry.RetentionHours
	}
	if hours <= 0 {
		return
	}
	// 孤儿桶清扫只在历史版本遗留未清干净时周期执行（#98）：当前
	// DeleteHistogramsBefore 已随摘要同批删桶，孤儿只减不增——启动首轮
	// 清完为零后不再做 NOT IN 扫描。
	orphanSweepNeeded := true
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cutoff := time.Now().UTC().Add(-time.Duration(hours) * time.Hour)
			removedSamples, err := s.repo.DeleteHistogramsBefore(ctx, cutoff)
			if err != nil {
				logger.Warn("bpf histogram retention failed", "error", err.Error())
				continue
			}
			removedEvents, err := s.repo.DeleteEventsBefore(ctx, cutoff)
			if err != nil {
				logger.Warn("bpf event retention failed", "error", err.Error())
				continue
			}
			if orphanSweepNeeded {
				orphans, err := s.repo.DeleteOrphanHistogramBuckets(ctx)
				if err != nil {
					logger.Warn("bpf bucket retention failed", "error", err.Error())
				} else if orphans == 0 {
					orphanSweepNeeded = false
					logger.Info("bpf orphan bucket sweep clean; disabling periodic sweep")
				}
			}
			// ClickHouse 侧由表级 TTL 在后台 merge 时增量过期，不再每小时
			// 发 ALTER TABLE DELETE（百万行表的重复 mutation 代价远高于 TTL）。
			// rollup 分层清理：各层按自己的保留期独立清理（原始层缩短时
			// 由 rollup 层承担长期留存，故不能用原始层 cutoff）。
			for _, granularity := range rollupGranularities {
				rollupHours := rollupRetentionHours(granularity)
				if rollupHours <= 0 {
					continue
				}
				rollupCutoff := time.Now().UTC().Add(-time.Duration(rollupHours) * time.Hour)
				removed, err := s.repo.DeleteRollupsBefore(ctx, granularity, rollupCutoff)
				if err != nil {
					logger.Warn("bpf rollup retention failed",
						"granularity", granularity, "error", err.Error())
					continue
				}
				if removed > 0 {
					logger.Info("bpf rollup retention cleaned",
						"granularity", granularity, "rows", removed)
				}
			}
			if removedSamples > 0 || removedEvents > 0 {
				logger.Info("bpf telemetry retention cleaned",
					"histograms", removedSamples, "events", removedEvents)
			}
		}
	}
}
