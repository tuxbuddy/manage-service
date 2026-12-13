// query.go bpf 遥测的查询面：直方图分位数 / 桶分布（按时间范围 + 标签归并）
// 与内核事件列表。查询始终走关系库——ClickHouse 镜像是长期分析副本，
// 关系库摘要本身就是 ClickHouse 未启用/离线时的降级形态（issue #8 验收第 5 条）。
package bpftelemetry

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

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
		agents, err := s.agents.ListByProject(ctx, projectID)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
		}
		for _, agent := range agents {
			if agent.ID == agentID {
				return []uint64{agentID}, nil
			}
		}
		return nil, apperrors.BadRequest("agent does not belong to the project")
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
	}
	ids := make([]uint64, 0, len(agents))
	for _, agent := range agents {
		ids = append(ids, agent.ID)
	}
	return ids, nil
}

// QueryHistograms 归并窗口内的直方图摘要与逐桶行，返回按 kind 的分位数 /
// 桶分布（验收第 2 条）。kind 为空时返回全部 kind 的分布。
func (s *Service) QueryHistograms(ctx context.Context, operator *model.User, q HistogramQuery,
) ([]*HistogramDistribution, error) {
	agentIDs, err := s.projectAgentIDs(ctx, operator, q.ProjectID, q.AgentID)
	if err != nil {
		return nil, err
	}
	if len(agentIDs) == 0 {
		return []*HistogramDistribution{}, nil
	}
	limit := q.Limit
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	samples, err := s.repo.ListHistograms(ctx, dao.HistogramFilter{
		AgentIDs: agentIDs, AgentID: q.AgentID, ResourceID: q.ResourceID, Kind: q.Kind,
		From: q.From, To: q.To, Limit: limit,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query bpf histograms failed", err)
	}
	samples = filterByLabels(samples, q.LabelFilters)
	byKind := map[string]*HistogramDistribution{}
	for _, sample := range samples {
		dist, ok := byKind[sample.Kind]
		if !ok {
			dist = &HistogramDistribution{Kind: sample.Kind, Unit: sample.Unit,
				Buckets: []BucketPoint{}, QualityCounts: map[string]int{}}
			byKind[sample.Kind] = dist
		}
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
	// 逐桶归并：同一 le 的累计计数跨批次求和（窗口内分布）。桶行不过滤
	// 标签——标签过滤作用于摘要选择，分布按窗口内全量桶归并（与看板
	// 「选中 kind 的时间窗分布」语义一致）。
	buckets, err := s.repo.ListHistogramBuckets(ctx, dao.HistogramBucketsFilter{
		AgentID: q.AgentID, AgentIDs: agentIDs, ResourceID: q.ResourceID, Kind: q.Kind,
		From: q.From, To: q.To, Limit: 20000,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query bpf histogram buckets failed", err)
	}
	merged := map[string]map[float64]uint64{}
	for _, bucket := range buckets {
		if _, ok := byKind[bucket.Kind]; !ok {
			continue
		}
		if _, ok := merged[bucket.Kind]; !ok {
			merged[bucket.Kind] = map[float64]uint64{}
		}
		merged[bucket.Kind][bucket.LE] += bucket.Count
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
		out = append(out, dist)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out, nil
}

// quantiles 从升序累计桶计算分位数（桶上界近似，与节点侧 HistogramSummaryOf
// 同口径：目标序 = ceil(total*q)，累计计数达到目标的第一个桶上界）。
func quantiles(buckets []BucketPoint, total uint64) (float64, float64, float64) {
	if total == 0 || len(buckets) == 0 {
		return 0, 0, 0
	}
	pick := func(q float64) float64 {
		target := uint64(float64(total)*q + 0.9999999999)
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
	rows, err := s.repo.ListKernelEvents(ctx, dao.EventFilter{
		AgentIDs: agentIDs, AgentID: q.AgentID, ResourceID: q.ResourceID,
		Kind: q.Kind, Severity: q.Severity, Quality: q.Quality,
		From: q.From, To: q.To, Limit: q.Limit,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query bpf kernel events failed", err)
	}
	return rows, nil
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
			// 摘要行先过期，孤儿桶随后清一次（幂等）。
			if err := s.repo.DeleteOrphanHistogramBuckets(ctx); err != nil {
				logger.Warn("bpf bucket retention failed", "error", err.Error())
			}
			if removedSamples > 0 || removedEvents > 0 {
				logger.Info("bpf telemetry retention cleaned",
					"histograms", removedSamples, "events", removedEvents)
			}
		}
	}
}
