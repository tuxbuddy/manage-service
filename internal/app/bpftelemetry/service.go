// Package bpftelemetry 承接 bpf-event/v1 遥测（eBPF 直方图批次与内核事件）
// 的入库、幂等去重与查询（issue #8，对齐 manage-agent#1/#8 与 system-monitor
// Evidence Contract）。
//
// 时间语义（验收第 3 条）：
//   - observed_at 是事件在内核/节点发生的原始时间，spool 补发时原样保留，
//     绝不改写成入库时间；
//   - maxFutureSkew 只约束未来：observed_at 超前于服务端时钟且超出容忍值时，
//     按 quality=stale 落库并记录 reason（不拒收、不改时间）；
//   - 历史补发按独立窗口（BPF_HISTORY_WINDOW_HOURS，缺省 24h）接收：窗口内
//     的历史事件正常入库；早于窗口的按 quality=stale 落库（保留取证价值，
//     看板可按 quality 过滤）。
//
// 存储分层：关系库始终写入（摘要 + 逐桶 + 事件，作为降级查询面与元数据层）；
// ClickHouse 启用时逐桶/事件镜像一份用于长期分析，镜像失败不影响主链路
// （记录日志），未启用时行为完全一致——「关系库摘要」即明确的降级形态。
package bpftelemetry

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/oekit/pkg/encoding"

	"github.com/prometheus/client_golang/prometheus"

	ekitmetrics "github.com/oekit/metrics"

	bpfevent "github.com/tuxbuddy/manage-service/internal/app/bpfevent"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// maxFutureSkew 只约束未来时间（历史补发走 HistoryWindowHours）。
const maxFutureSkew = 10 * time.Minute

var (
	// ingestItems 摄取结果计数：type（histogram/kernel_event）× result
	// （accepted/duplicate/stale/rejected_invalid/rejected_oversize/write_failed）。
	ingestItems = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "bpf_telemetry_items_total",
		Help: "bpf-event/v1 telemetry items ingested by type and result",
	}, []string{"type", "result"})

	registerOnce sync.Once
)

func registerMetrics() {
	registerOnce.Do(func() {
		ekitmetrics.Registry.MustRegister(ingestItems)
	})
}

func countIngest(itemType, result string) {
	registerMetrics()
	ingestItems.WithLabelValues(itemType, result).Inc()
}

// Service 是 bpf 遥测的领域服务。
type Service struct {
	repo   *dao.BPFTelemetryRepository
	agents *dao.AgentRepository
	ch     *clickhouseMirror
}

func NewService() *Service {
	registerMetrics()
	return &Service{
		repo:   dao.NewBPFTelemetryRepository(),
		agents: dao.NewAgentRepository(),
		ch:     sharedClickHouseMirror(),
	}
}

func historyWindow() time.Duration {
	hours := 24
	if conf.GlobalConfig != nil && conf.GlobalConfig.BPFTelemetry.HistoryWindowHours > 0 {
		hours = conf.GlobalConfig.BPFTelemetry.HistoryWindowHours
	}
	return time.Duration(hours) * time.Hour
}

func maxItemsPerPayload() int {
	if conf.GlobalConfig != nil && conf.GlobalConfig.BPFTelemetry.MaxItemsPerPayload > 0 {
		return conf.GlobalConfig.BPFTelemetry.MaxItemsPerPayload
	}
	return 1000
}

// IngestTyped 处理一次 data_type 41/42 的类型化上报，返回入库条数。
// 每条独立处置：非法条目计数并跳过（单条坏数据不拖垮整批），时间越界
// （过未来 / 超历史窗口）按 stale 落库保留原始 observed_at。
func (s *Service) IngestTyped(ctx context.Context, agentID uint64, payload *plugindata.TypedPayload) (int, error) {
	now := time.Now().UTC()
	window := historyWindow()
	itemType := "kernel_event"
	if payload.DataType == plugindata.DataTypeBPFHistogram {
		itemType = "histogram"
	}
	// The client retires the entire plugin message on a positive receipt.
	// Acknowledging a prefix silently loses every remaining event.
	if len(payload.Items) > maxItemsPerPayload() {
		for range payload.Items {
			countIngest(itemType, "rejected_oversize")
		}
		return 0, apperrors.PayloadTooLarge("BPF telemetry batch exceeds the configured item limit")
	}
	inserted := 0
	// ClickHouse 为主存储时先把内核事件攒批（一次上报最多 1000 条），
	// 循环结束后统一做幂等查重 + 批量写入，避免逐条 HTTP 往返。
	type pendingKernelEvent struct {
		row      *model.BPFKernelEvent
		itemType string
	}
	var pendingEvents []pendingKernelEvent
	// 稳定资源标识（issue #6）：节点未显式携带 resource_id 的条目按 agent
	// uuid 回填——历史证据引用不随 IP 漂移。一次解析整批复用。
	var agentResourceID string
	resolved := false
	for i, item := range payload.Items {
		if item.ResourceID == "" && !resolved {
			agentResourceID = s.resolveAgentResourceID(ctx, agentID)
			resolved = true
		}
		if item.ResourceID == "" && agentResourceID != "" {
			payload.Items[i].ResourceID = agentResourceID
			item.ResourceID = agentResourceID
		}
		observed, ok := bpfevent.ParseObservedAt(item.ObservedAt)
		if !ok {
			// 契约时间非法；分流解码已按错误码拦截，这里兜底跳过。
			countIngest(itemType, "rejected_invalid")
			continue
		}
		quality, reason := model.BPFQualityValid, ""
		switch {
		case observed.After(now.Add(maxFutureSkew)):
			// 只约束未来：不拒收不改时间，标记 stale 供看板过滤。
			quality, reason = model.BPFQualityStale, "future_skew_exceeded"
			countIngest(itemType, "stale")
		case observed.Before(now.Add(-window)):
			// 早于历史窗口：保留取证价值，标记 stale。
			quality, reason = model.BPFQualityStale, "history_window_exceeded"
			countIngest(itemType, "stale")
		}
		if item.IsHistogram {
			ok, err := s.insertHistogram(ctx, agentID, payload, item, observed, now, quality, reason)
			if err != nil {
				return inserted, err
			}
			if ok {
				inserted++
				countIngest(itemType, "accepted")
			} else {
				countIngest(itemType, "duplicate")
			}
			continue
		}
		if s.ch != nil {
			pendingEvents = append(pendingEvents, pendingKernelEvent{
				row:      buildKernelEventRow(agentID, payload, item, observed, now, quality, reason),
				itemType: itemType,
			})
			continue
		}
		ok, err := s.insertKernelEvent(ctx, agentID, payload, item, observed, now, quality, reason)
		if err != nil {
			return inserted, err
		}
		if ok {
			inserted++
			countIngest(itemType, "accepted")
		} else {
			countIngest(itemType, "duplicate")
		}
	}
	if len(pendingEvents) > 0 {
		rows := make([]*model.BPFKernelEvent, len(pendingEvents))
		for i, pending := range pendingEvents {
			rows[i] = pending.row
		}
		added, err := s.insertKernelEventsCH(ctx, agentID, rows)
		if err != nil {
			return inserted, err
		}
		for i, pending := range pendingEvents {
			if added[i] {
				inserted++
				countIngest(pending.itemType, "accepted")
			} else {
				countIngest(pending.itemType, "duplicate")
			}
		}
	}
	return inserted, nil
}

// resolveAgentResourceID 取节点的稳定资源标识（agent uuid，issue #6）；
// 节点不存在/uuid 缺失时返回空（resource_id 保持节点原值或为空）。
func (s *Service) resolveAgentResourceID(ctx context.Context, agentID uint64) string {
	uuid, err := s.agents.AgentUUIDByID(ctx, agentID)
	if err != nil {
		return ""
	}
	return uuid
}

func (s *Service) insertHistogram(ctx context.Context, agentID uint64, payload *plugindata.TypedPayload,
	item plugindata.TypedItem, observed, now time.Time, quality, reason string,
) (bool, error) {
	eventID := histogramEventID(agentID, payload.Plugin, item)
	row := &model.BPFHistogramSample{
		EventID: eventID, AgentID: agentID, ResourceID: item.ResourceID,
		Kind: item.Kind, Unit: item.Unit,
		BucketCount: len(item.Buckets), TotalCount: item.Summaries.Count,
		Sum: item.Summaries.Sum, Min: item.Summaries.Min, Max: item.Summaries.Max,
		P50: item.P50, P99: item.P99,
		LabelsJSON:  bpfevent.CanonicalLabels(item.Labels),
		ArtifactRef: item.ArtifactRef, Source: item.Source,
		Quality: quality, Reason: reason,
		Plugin: payload.Plugin, AgentVersion: payload.Version,
		ObservedAt: observed, IngestedAt: now,
	}
	buckets := make([]model.BPFHistogramBucket, 0, len(item.Buckets))
	for _, bucket := range item.Buckets {
		buckets = append(buckets, model.BPFHistogramBucket{
			AgentID: agentID, ResourceID: item.ResourceID,
			Kind: item.Kind, LE: bucket.LE, Count: bucket.Count,
			ObservedAt: observed, IngestedAt: now,
		})
	}
	var rollups []*model.BPFHistogramRollup
	if rollupEnabled() {
		rollups = buildRollupRows(agentID, item.ResourceID, item.Kind, item, observed, now)
	}
	inserted, err := s.repo.InsertHistogram(ctx, *row, buckets, rollups)
	recordHistogramWrite(inserted, err)
	if err != nil {
		countIngest("histogram", "write_failed")
		return false, apperrors.Wrap(apperrors.CodeDBError, "persist histogram failed", err)
	}
	if !inserted {
		return false, nil
	}
	// ClickHouse is a separate, optional mirror. Only enqueue after commit.
	s.ch.mirrorHistogram(agentID, item, observed, now)
	return true, nil
}

func buildKernelEventRow(agentID uint64, payload *plugindata.TypedPayload,
	item plugindata.TypedItem, observed, now time.Time, quality, reason string,
) *model.BPFKernelEvent {
	severity := model.DefaultBPFSeverity(item.Kind)
	if raw, ok := item.Labels["severity"].(string); ok && raw != "" {
		severity = raw
	}
	return &model.BPFKernelEvent{
		EventID: kernelEventID(agentID, payload.Plugin, item),
		AgentID: agentID, ResourceID: item.ResourceID,
		Kind: item.Kind, Severity: severity,
		Value: item.Value, Unit: item.Unit,
		LabelsJSON:  bpfevent.CanonicalLabels(item.Labels),
		PayloadJSON: string(item.Raw),
		ArtifactRef: item.ArtifactRef, Source: item.Source,
		Quality: quality, Reason: reason,
		Plugin: payload.Plugin, AgentVersion: payload.Version,
		ObservedAt: observed, IngestedAt: now,
	}
}

func (s *Service) insertKernelEvent(ctx context.Context, agentID uint64, payload *plugindata.TypedPayload,
	item plugindata.TypedItem, observed, now time.Time, quality, reason string,
) (bool, error) {
	row := buildKernelEventRow(agentID, payload, item, observed, now, quality, reason)
	return s.repo.InsertKernelEvent(ctx, row)
}

// insertKernelEventsCH 批量写入内核事件到 ClickHouse 并保持关系库的
// 「新插入/重复」逐条语义：批内重复直接判重，再按同节点 + 时间窗口查已
// 存在的 event_id 过滤重复，剩余新行一次批量 INSERT。
func (s *Service) insertKernelEventsCH(ctx context.Context, agentID uint64,
	rows []*model.BPFKernelEvent,
) ([]bool, error) {
	result := make([]bool, len(rows))
	first := make(map[string]int, len(rows))
	ids := make([]string, 0, len(rows))
	minT, maxT := time.Time{}, time.Time{}
	for i, row := range rows {
		if _, ok := first[row.EventID]; ok {
			continue
		}
		first[row.EventID] = i
		ids = append(ids, row.EventID)
		if minT.IsZero() || row.ObservedAt.Before(minT) {
			minT = row.ObservedAt
		}
		if maxT.IsZero() || row.ObservedAt.After(maxT) {
			maxT = row.ObservedAt
		}
	}
	if len(ids) == 0 {
		return result, nil
	}
	existing, err := s.ch.ExistingEventIDs(ctx, agentID, minT, maxT)
	if err != nil {
		return nil, err
	}
	fresh := make([]*model.BPFKernelEvent, 0, len(ids))
	freshIDs := make(map[string]bool, len(ids))
	for id, idx := range first {
		if existing[id] {
			continue
		}
		fresh = append(fresh, rows[idx])
		freshIDs[id] = true
	}
	if len(fresh) > 0 {
		if err := s.ch.InsertEvents(ctx, fresh); err != nil {
			return nil, err
		}
	}
	for id, idx := range first {
		result[idx] = freshIDs[id]
	}
	return result, nil
}

// histogramEventID / kernelEventID 计算幂等去重指纹：agent + 插件 + 条目
// 内容（kind/observed_at/单位/标签/桶或值）。agent 重试与 spool 补发产生
// 相同字节流 → 相同指纹 → 唯一索引去重，避免重复告警。
func fingerprint(parts ...string) string {
	return encoding.Sha256Hex([]byte(joinParts(parts)))
}

func histogramEventID(agentID uint64, plugin string, item plugindata.TypedItem) string {
	return fingerprint("hist", uint64String(agentID), plugin, item.Kind, item.ObservedAt,
		item.Unit, item.ResourceID, item.ArtifactRef,
		bpfevent.CanonicalLabels(item.Labels), bucketsFingerprint(item.Buckets))
}

func kernelEventID(agentID uint64, plugin string, item plugindata.TypedItem) string {
	return fingerprint("evt", uint64String(agentID), plugin, item.Kind, item.ObservedAt,
		item.Unit, item.ResourceID, item.ArtifactRef,
		bpfevent.CanonicalLabels(item.Labels), floatString(item.Value))
}

func bucketsFingerprint(buckets []bpfevent.Bucket) string {
	out := make([]byte, 0, len(buckets)*24)
	for _, bucket := range buckets {
		out = append(out, floatString(bucket.LE)...)
		out = append(out, ':')
		out = append(out, uint64String(bucket.Count)...)
		out = append(out, ';')
	}
	return string(out)
}

func joinParts(parts []string) string {
	out := ""
	for i, part := range parts {
		if i > 0 {
			out += "|"
		}
		out += part
	}
	return out
}

func uint64String(v uint64) string {
	return strconv.FormatUint(v, 10)
}

func floatString(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}
