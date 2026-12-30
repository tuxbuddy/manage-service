// mapping_test.go OTel 语义映射表的判据背书（manage-service#39）：
// 指标名与 Prometheus 导出面逐字一致（判据 2）、资源属性构造、severity
// 映射、事件 kind 与 Evidence Contract 1:1（判据 1）。
package otelexport

import (
	"testing"
	"time"

	collectorlogsv1 "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"

	bpfevent "github.com/tuxbuddy/manage-service/internal/app/bpfevent"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// promFaceGolden 是 Prometheus 导出面的黄金清单：样本名 → 面上指标名。
//
// 逐字取自 manage-agent 源码（判据 2 的对账真相源）：
//   - internal/metrics/sources.go hostMetricDescs（Namespace="manage_agent"）；
//   - internal/metrics/process.go descAgent* 与 SelfSamples 样本名；
//   - internal/metrics/sources.go descTelemetry* / descOutbox* /
//     descCommandQueueDepth。
//
// 该表与 promFace 任一方向漂移（本表改了没改映射表、或映射表改了没改
// 本表）都会让本用例判红——指标名不允许出现双口径。
var promFaceGolden = map[string]string{
	"cpu_usage":                     "manage_agent_host_cpu_usage_percent",
	"load1":                         "manage_agent_host_load1",
	"load5":                         "manage_agent_host_load5",
	"load15":                        "manage_agent_host_load15",
	"mem_total_kb":                  "manage_agent_host_mem_total_bytes",
	"mem_used_kb":                   "manage_agent_host_mem_used_bytes",
	"mem_usage":                     "manage_agent_host_mem_usage_percent",
	"disk_total_kb":                 "manage_agent_host_disk_total_bytes",
	"disk_used_kb":                  "manage_agent_host_disk_used_bytes",
	"disk_usage":                    "manage_agent_host_disk_usage_percent",
	"net_rx_bytes":                  "manage_agent_host_net_rx_bytes_total",
	"net_tx_bytes":                  "manage_agent_host_net_tx_bytes_total",
	"cpu_count":                     "manage_agent_host_cpu_count",
	"agent_goroutines":              "manage_agent_agent_goroutines",
	"agent_uptime_seconds":          "manage_agent_agent_uptime_seconds",
	"agent_mem_used_bytes":          "manage_agent_agent_mem_used_bytes",
	"agent_cpu_percent":             "manage_agent_agent_cpu_percent",
	"agent_telemetry_dropped_total": "manage_agent_telemetry_dropped_total",
	"agent_telemetry_spool_items":   "manage_agent_telemetry_spool_items",
	"agent_telemetry_spool_bytes":   "manage_agent_telemetry_spool_bytes",
	"agent_outbox_pending":          "manage_agent_outbox_entries",
	"agent_command_queue_depth":     "manage_agent_command_queue_depth",
}

// TestMetricNamesIdenticalToPrometheusFace 判据 2：OTel 指标名与
// Prometheus 导出面逐字一致；未登记样本名不进导出面。
func TestMetricNamesIdenticalToPrometheusFace(t *testing.T) {
	// 方向一：黄金清单里的每个样本，映射表必须给出完全一致的名字。
	for sample, want := range promFaceGolden {
		def, ok := metricDefOf(sample)
		if !ok {
			t.Fatalf("样本 %q 未登记进映射表（Prometheus 面存在该指标）", sample)
		}
		if def.Name != want {
			t.Fatalf("样本 %q → %q，与 Prometheus 导出面 %q 不一致（双口径）",
				sample, def.Name, want)
		}
	}
	// 方向二：映射表不允许存在黄金清单之外的条目（防止私加未对账指标名）。
	for sample := range promFace {
		if _, ok := promFaceGolden[sample]; !ok {
			t.Fatalf("映射表条目 %q 不在 Prometheus 面黄金清单内（未对账）", sample)
		}
	}
	// 未登记样本名不进导出面（与「未登记的样本名不进入指标面」同口径）。
	for _, sample := range []string{"topk.sched.migrations", "custom_metric", ""} {
		if _, ok := metricDefOf(sample); ok {
			t.Fatalf("未登记样本 %q 被放行进导出面", sample)
		}
	}
	// KB→bytes 换算与 counter 判定同 Prometheus 面 hostValue/hostCounter。
	for _, sample := range []string{"mem_total_kb", "mem_used_kb", "disk_total_kb", "disk_used_kb"} {
		def, ok := metricDefOf(sample)
		if !ok || def.Scale != 1024 {
			t.Fatalf("样本 %q Scale = %v，want 1024（KB→bytes）", sample, def.Scale)
		}
	}
	for _, sample := range []string{"net_rx_bytes", "net_tx_bytes"} {
		def, ok := metricDefOf(sample)
		if !ok || !def.Counter {
			t.Fatalf("样本 %q 应为 counter（同 hostCounter）", sample)
		}
	}
	if def, _ := metricDefOf("cpu_usage"); def.Counter {
		t.Fatalf("cpu_usage 应为 gauge")
	}
}

// TestResourceAttributesFromFixture 资源属性构造（fixture 标签 →
// host.name / host.ip / service.name / tuxbuddy.*）。
func TestResourceAttributesFromFixture(t *testing.T) {
	agent := &model.Agent{
		ID: 42, AgentUUID: "uuid-otel", Hostname: "node-otel", IP: "10.1.2.3",
	}
	attrs := resourceAttrs(agent, "")
	got := map[string]string{}
	for _, a := range attrs {
		got[a.GetKey()] = a.GetValue().GetStringValue()
	}
	want := map[string]string{
		"host.name":            "node-otel",
		"host.ip":              "10.1.2.3",
		"service.name":         ServiceNameAttr,
		"tuxbuddy.agent.id":    "42",
		"tuxbuddy.resource.id": "uuid-otel",
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("resource attr %s = %q, want %q", key, got[key], value)
		}
	}
	// 事件行 resource_id（节点侧通常为主机名）优先于资产行 hostname。
	override := resourceAttrs(agent, "host-from-event")
	if override[0].GetValue().GetStringValue() != "host-from-event" {
		t.Fatalf("host.name override = %q, want host-from-event",
			override[0].GetValue().GetStringValue())
	}
	// 资产缺失时降级为仅 service.name（不 panic、不产出空 host.name）。
	none := resourceAttrs(nil, "")
	if len(none) != 1 || none[0].GetValue().GetStringValue() != ServiceNameAttr {
		t.Fatalf("nil agent attrs = %v, want only service.name", none)
	}
}

// TestSeverityMapping severity 字符串 → OTLP severity_number 映射。
func TestSeverityMapping(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"info", "SEVERITY_NUMBER_INFO"},
		{"warning", "SEVERITY_NUMBER_WARN"},
		{"critical", "SEVERITY_NUMBER_FATAL"},
		{"error", "SEVERITY_NUMBER_ERROR"},
		{"", "SEVERITY_NUMBER_INFO"},
		{"unknown-level", "SEVERITY_NUMBER_INFO"},
	}
	for _, tc := range cases {
		n, text := severityOf(tc.in)
		if got := n.String(); got != tc.want {
			t.Fatalf("severityOf(%q) = %s, want %s", tc.in, got, tc.want)
		}
		if tc.in != "" && text != tc.in {
			t.Fatalf("severity_text = %q, want 原串 %q", text, tc.in)
		}
	}
}

// TestEventKindAlignment 判据 1：Evidence Contract 的 kind 与日志
// event.name 1:1——共享命名表里的每个 kind 都能原样导出，且导出请求里
// 不出现表外的第二套事件名。
func TestEventKindAlignment(t *testing.T) {
	agents := map[uint64]*model.Agent{7: {ID: 7, Hostname: "node-kind"}}
	now := time.Now().UTC()
	events := make([]*mappedEvent, 0, len(bpfevent.EventKinds))
	for _, k := range bpfevent.EventKinds {
		events = append(events, &mappedEvent{row: &model.BPFKernelEvent{
			ID: 1, EventID: "ev-" + k.Kind, AgentID: 7, Kind: k.Kind,
			Severity: model.DefaultBPFSeverity(k.Kind), Value: 1, Unit: k.Unit,
			Quality: model.BPFQualityValid, ObservedAt: now, IngestedAt: now,
		}})
	}
	body, err := buildLogsRequest(events, agents)
	if err != nil {
		t.Fatalf("build logs request: %v", err)
	}
	var req collectorlogsv1.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	seen := map[string]string{} // event.name → body
	for _, rl := range req.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, rec := range sl.LogRecords {
				name := ""
				for _, attr := range rec.GetAttributes() {
					if attr.GetKey() == attrEventName {
						name = attr.GetValue().GetStringValue()
					}
				}
				if name == "" {
					t.Fatalf("日志记录缺少 event.name 属性")
				}
				recordBody := rec.GetBody().GetStringValue()
				if recordBody != name {
					t.Fatalf("event.name=%q 与 body=%q 不一致（同一语义必须同名）",
						name, recordBody)
				}
				seen[name] = recordBody
			}
		}
	}
	// 1:1：共享命名表的每个 kind 都导出，且没有表外事件名。
	if len(seen) != len(bpfevent.EventKinds) {
		t.Fatalf("导出 kind 数 = %d, want %d（共享命名表）",
			len(seen), len(bpfevent.EventKinds))
	}
	for _, k := range bpfevent.EventKinds {
		if _, ok := seen[k.Kind]; !ok {
			t.Fatalf("kind %q 未导出（1:1 缺口）", k.Kind)
		}
	}
	// severity 按 kind 推导落进记录（memory.oom → critical → FATAL）。
	oom := findRecord(t, &req, "memory.oom")
	if oom.GetSeverityNumber().String() != "SEVERITY_NUMBER_FATAL" {
		t.Fatalf("memory.oom severity = %s, want FATAL",
			oom.GetSeverityNumber().String())
	}
	if oom.GetSeverityText() != "critical" {
		t.Fatalf("memory.oom severity_text = %q, want critical", oom.GetSeverityText())
	}
}

// TestMetricRequestShape 指标请求结构：Gauge/Sum 分流、KB 换算、
// datapoint 属性与资源属性。
func TestMetricRequestShape(t *testing.T) {
	agents := map[uint64]*model.Agent{9: {ID: 9, Hostname: "node-shape", IP: "10.0.0.9"}}
	now := time.Now().UTC()
	rows := []mappedRow{
		{row: &model.MetricSample{AgentID: 9, Metric: "cpu_usage", Value: 42.5,
			Tags: "cpu=0", TS: now}, def: mustDef(t, "cpu_usage")},
		{row: &model.MetricSample{AgentID: 9, Metric: "mem_used_kb", Value: 100,
			Tags: "", TS: now}, def: mustDef(t, "mem_used_kb")},
		{row: &model.MetricSample{AgentID: 9, Metric: "net_rx_bytes", Value: 7,
			Tags: "", TS: now}, def: mustDef(t, "net_rx_bytes")},
	}
	body, err := buildMetricsRequest(rows, agents)
	if err != nil {
		t.Fatalf("build metrics request: %v", err)
	}
	var req collectormetricsv1.ExportMetricsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(req.ResourceMetrics) != 1 {
		t.Fatalf("ResourceMetrics = %d, want 1", len(req.ResourceMetrics))
	}
	hostName := ""
	for _, a := range req.ResourceMetrics[0].GetResource().GetAttributes() {
		if a.GetKey() == "host.name" {
			hostName = a.GetValue().GetStringValue()
		}
	}
	if hostName != "node-shape" {
		t.Fatalf("host.name = %q, want node-shape", hostName)
	}

	// cpu_usage → Gauge，datapoint 属性来自样本 tags。
	cpu := findMetric(t, &req, "manage_agent_host_cpu_usage_percent")
	dps := cpu.GetGauge().GetDataPoints()
	if len(dps) != 1 || dps[0].GetAsDouble() != 42.5 {
		t.Fatalf("cpu datapoints = %v, want single 42.5", dps)
	}
	attr := ""
	for _, a := range dps[0].GetAttributes() {
		if a.GetKey() == "cpu" {
			attr = a.GetValue().GetStringValue()
		}
	}
	if attr != "0" {
		t.Fatalf("cpu attr = %q, want 0", attr)
	}

	// mem_used_kb → 值 ×1024（与 Prometheus 面 hostValue 同口径）。
	mem := findMetric(t, &req, "manage_agent_host_mem_used_bytes")
	if dp := mem.GetGauge().GetDataPoints(); len(dp) != 1 || dp[0].GetAsDouble() != 100*1024 {
		t.Fatalf("mem_used_kb datapoint = %v, want 102400", dp)
	}

	// net_rx_bytes → Sum（单调累加，与 Prometheus counter 语义一致）。
	net := findMetric(t, &req, "manage_agent_host_net_rx_bytes_total")
	sum := net.GetSum()
	if sum == nil || !sum.GetIsMonotonic() {
		t.Fatalf("net_rx_bytes 应为单调 Sum")
	}
	if sum.GetDataPoints()[0].GetAsDouble() != 7 {
		t.Fatalf("net_rx_bytes value = %v, want 7", sum.GetDataPoints()[0].GetAsDouble())
	}
}

func mustDef(t *testing.T, sample string) metricDef {
	t.Helper()
	def, ok := metricDefOf(sample)
	if !ok {
		t.Fatalf("样本 %q 未登记", sample)
	}
	return def
}

// findMetric 按指标名取请求里的 Metric。
func findMetric(t *testing.T, req *collectormetricsv1.ExportMetricsServiceRequest,
	name string,
) *metricsv1.Metric {
	t.Helper()
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == name {
					return m
				}
			}
		}
	}
	t.Fatalf("指标 %q 不在请求内", name)
	return nil
}

// findRecord 按 event.name 取请求里的日志记录。
func findRecord(t *testing.T, req *collectorlogsv1.ExportLogsServiceRequest,
	name string,
) *logsv1.LogRecord {
	t.Helper()
	for _, rl := range req.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, rec := range sl.LogRecords {
				for _, attr := range rec.Attributes {
					if attr.GetKey() == attrEventName &&
						attr.GetValue().GetStringValue() == name {
						return rec
					}
				}
			}
		}
	}
	t.Fatalf("event.name=%q 不在请求内", name)
	return nil
}

func TestContainerWindowGaugeKeepsIdentityAndScale(t *testing.T) {
	rows := []mappedRow{}
	for _, id := range []string{"A", "B"} {
		row := &model.MetricSample{AgentID: 9, Metric: "container_cpu_throttled", Value: 58, Tags: "container.id=spoof,container_id=" + id + ",pod_uid=P,other=private", TS: time.Now().UTC()}
		def, ok := definitionFor(row)
		if !ok {
			t.Fatal("dropped valid identity")
		}
		rows = append(rows, mappedRow{row: row, def: def})
	}
	body, err := buildMetricsRequest(rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	var req collectormetricsv1.ExportMetricsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	m := findMetric(t, &req, "container_cpu_throttled")
	dps := m.GetGauge().GetDataPoints()
	if m.GetUnit() != "%" || len(dps) != 2 {
		t.Fatalf("gauge=%v", m)
	}
	for i, id := range []string{"A", "B"} {
		a := dps[i].GetAttributes()
		if dps[i].GetAsDouble() != 58 || len(a) != 2 || a[0].Key != "container.id" || a[0].GetValue().GetStringValue() != id || a[1].Key != "k8s.pod.uid" || a[1].GetValue().GetStringValue() != "P" {
			t.Fatalf("wrong identity/scale: %v", dps[i])
		}
	}
	for _, tags := range []string{"", "pod_uid=P", "container_id=A,container_id=B", "container.id=spoof"} {
		if _, ok := definitionFor(&model.MetricSample{Metric: "container_cpu_throttled", Tags: tags}); ok {
			t.Fatalf("accepted %q", tags)
		}
	}
	for name, def := range containerFace {
		if def.Name != name || def.Counter {
			t.Fatalf("window def %v", def)
		}
		if _, exists := promFace[name]; exists {
			t.Fatalf("overlap %s", name)
		}
		row := &model.MetricSample{Metric: name, Tags: "container_id=A"}
		if _, ok := definitionFor(row); ok == perInterface(name) {
			t.Fatalf("interface validation %s", name)
		}
		row.Tags += ",name=eth0"
		if _, ok := definitionFor(row); !ok {
			t.Fatalf("unregistered %s", name)
		}
	}
	if _, ok := definitionFor(&model.MetricSample{Metric: "container_series_dropped"}); !ok {
		t.Fatal("host gauge requires no id")
	}
	if _, ok := definitionFor(&model.MetricSample{Metric: "cpu.cgroup_throttled_ratio"}); ok {
		t.Fatal("replay is not plugin data")
	}
}
