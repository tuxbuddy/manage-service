package otelexport

import (
	"encoding/json"
	"sort"

	collectorlogsv1 "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// mappedRow 是一条已登记的指标样本（含其映射定义）。
type mappedRow struct {
	row *model.MetricSample
	def metricDef
}

// mappedEvent 是一条已登记的内核事件（kind 1:1 转日志记录）。
type mappedEvent struct {
	row *model.BPFKernelEvent
}

// scope 是导出面的 instrumentation scope（OTLP InstrumentationScope）。
func scope() *commonv1.InstrumentationScope {
	return &commonv1.InstrumentationScope{Name: ScopeName}
}

// scaleOf 归一化换算系数（map 字面量未写 Scale 时为 0 → 1）。
func scaleOf(def metricDef) float64 {
	if def.Scale == 0 {
		return 1
	}
	return def.Scale
}

// buildMetricsRequest 把一批指标样本编成 ExportMetricsServiceRequest：
// 按 (agent → 指标名) 分组，每个 agent 一个 ResourceMetrics（资源属性
// 取自 agents 资产行），主机指标名与 Prometheus 导出面一致。
func buildMetricsRequest(rows []mappedRow, agents map[uint64]*model.Agent) ([]byte, error) {
	// 稳定顺序：agent 升序 → 指标名升序（同一输入两次编码字节一致）。
	agentIDs := make([]uint64, 0, 8)
	seenAgent := map[uint64]bool{}
	byAgent := map[uint64]map[string]*metricsv1.Metric{}
	for _, mr := range rows {
		row, def := mr.row, mr.def
		if !seenAgent[row.AgentID] {
			seenAgent[row.AgentID] = true
			agentIDs = append(agentIDs, row.AgentID)
		}
		byMetric, ok := byAgent[row.AgentID]
		if !ok {
			byMetric = map[string]*metricsv1.Metric{}
			byAgent[row.AgentID] = byMetric
		}
		m, ok := byMetric[def.Name]
		if !ok {
			m = &metricsv1.Metric{Name: def.Name, Unit: def.Unit}
			if def.Counter {
				m.Data = &metricsv1.Metric_Sum{Sum: &metricsv1.Sum{
					IsMonotonic:            true,
					AggregationTemporality: metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
				}}
			} else {
				m.Data = &metricsv1.Metric_Gauge{Gauge: &metricsv1.Gauge{}}
			}
			byMetric[def.Name] = m
		}
		datapoint := &metricsv1.NumberDataPoint{
			Attributes:   datapointAttrs(row, def),
			TimeUnixNano: uint64(row.TS.UnixNano()),
			Value:        &metricsv1.NumberDataPoint_AsDouble{AsDouble: row.Value * scaleOf(def)},
		}
		switch data := m.Data.(type) {
		case *metricsv1.Metric_Gauge:
			data.Gauge.DataPoints = append(data.Gauge.DataPoints, datapoint)
		case *metricsv1.Metric_Sum:
			data.Sum.DataPoints = append(data.Sum.DataPoints, datapoint)
		}
	}
	sort.Slice(agentIDs, func(i, j int) bool { return agentIDs[i] < agentIDs[j] })

	resourceMetrics := make([]*metricsv1.ResourceMetrics, 0, len(agentIDs))
	for _, id := range agentIDs {
		names := make([]string, 0, len(byAgent[id]))
		for name := range byAgent[id] {
			names = append(names, name)
		}
		sort.Strings(names)
		mlist := make([]*metricsv1.Metric, 0, len(names))
		for _, name := range names {
			mlist = append(mlist, byAgent[id][name])
		}
		resourceMetrics = append(resourceMetrics, &metricsv1.ResourceMetrics{
			Resource: &resourcev1.Resource{Attributes: resourceAttrs(agents[id], "")},
			ScopeMetrics: []*metricsv1.ScopeMetrics{{
				Scope:   scope(),
				Metrics: mlist,
			}},
		})
	}
	req := &collectormetricsv1.ExportMetricsServiceRequest{
		ResourceMetrics: resourceMetrics,
	}
	return proto.Marshal(req)
}

// datapointAttrs 是单个指标点的属性：样本 tags + 指标定义的固定属性。
func datapointAttrs(row *model.MetricSample, def metricDef) []*commonv1.KeyValue {
	if _, ok := containerFace[row.Metric]; ok {
		return containerAttrs(row)
	}
	attrs := parseTags(row.Tags)
	for _, key := range sortedKeys(def.FixedAttrs) {
		attrs = append(attrs, kv(key, def.FixedAttrs[key]))
	}
	return attrs
}

// sortedKeys 稳定迭代 map 键。
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// buildLogsRequest 把一批内核事件编成 ExportLogsServiceRequest：
// **event.name = kind（1:1，不引入第二套语义）**，observed_at 为记录时间，
// severity 按映射表转 OTLP severity_number（severity_text 保留原串）。
func buildLogsRequest(rows []*mappedEvent, agents map[uint64]*model.Agent) ([]byte, error) {
	agentIDs := make([]uint64, 0, 8)
	seenAgent := map[uint64]bool{}
	byAgent := map[uint64][]*logsv1.LogRecord{}
	for _, me := range rows {
		row := me.row
		if !seenAgent[row.AgentID] {
			seenAgent[row.AgentID] = true
			agentIDs = append(agentIDs, row.AgentID)
		}
		byAgent[row.AgentID] = append(byAgent[row.AgentID], buildLogRecord(row))
	}
	sort.Slice(agentIDs, func(i, j int) bool { return agentIDs[i] < agentIDs[j] })

	resourceLogs := make([]*logsv1.ResourceLogs, 0, len(agentIDs))
	for _, id := range agentIDs {
		// 资源 host.name：事件行 resource_id（节点侧通常为主机名）优先，
		// 缺省回落 agents 资产行的 hostname（同批同节点，差异极罕见）。
		hostOverride := ""
		for _, me := range rows {
			if me.row.AgentID == id && me.row.ResourceID != "" {
				hostOverride = me.row.ResourceID
				break
			}
		}
		resourceLogs = append(resourceLogs, &logsv1.ResourceLogs{
			Resource: &resourcev1.Resource{Attributes: resourceAttrs(agents[id], hostOverride)},
			ScopeLogs: []*logsv1.ScopeLogs{{
				Scope:      scope(),
				LogRecords: byAgent[id],
			}},
		})
	}
	req := &collectorlogsv1.ExportLogsServiceRequest{
		ResourceLogs: resourceLogs,
	}
	return proto.Marshal(req)
}

// buildLogRecord 单条内核事件 → OTLP LogRecord。
func buildLogRecord(row *model.BPFKernelEvent) *logsv1.LogRecord {
	severityNumber, severityText := severityOf(row.Severity)
	attrs := []*commonv1.KeyValue{
		// 判据 1：kind 与日志 event.name 1:1（Evidence Contract 对齐）。
		kv(attrEventName, row.Kind),
		kvDouble(attrEventValue, row.Value),
	}
	if row.Unit != "" {
		attrs = append(attrs, kv(attrEventUnit, row.Unit))
	}
	if row.Quality != "" {
		attrs = append(attrs, kv(attrQuality, row.Quality))
	}
	attrs = append(attrs, parseJSONLabels(row.LabelsJSON)...)
	return &logsv1.LogRecord{
		TimeUnixNano:   uint64(row.ObservedAt.UnixNano()),
		SeverityNumber: severityNumber,
		SeverityText:   severityText,
		Body: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{
			StringValue: row.Kind,
		}},
		Attributes: attrs,
	}
}

// parseJSONLabels 解析事件标签（labels_json，JSON 对象）为属性集；
// 非对象 / 解析失败返回 nil（不阻断导出）。
func parseJSONLabels(raw string) []*commonv1.KeyValue {
	if raw == "" {
		return nil
	}
	labels := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &labels); err != nil {
		return nil
	}
	return labelAttrs(labels)
}
