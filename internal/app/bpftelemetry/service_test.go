package bpftelemetry

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/encoding/protowire"

	ekitmetrics "github.com/oekit/metrics"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// registryCounter 从共享 Registry 按指标名读取计数器当前值（跨包校验
// plugindata 的未知 data_type 计数）。
func registryCounter(t *testing.T, name string) float64 {
	t.Helper()
	families, err := ekitmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			if counter := metric.GetCounter(); counter != nil {
				return counter.GetValue()
			}
		}
	}
	return 0
}

// newBPFTestEnv 内存 SQLite + 管理员/项目/agent 种子 + 已装配的 TypedHandler
// （与生产 internal/app/services.Init 同装配序）。
func newBPFTestEnv(t *testing.T) (uint64, *model.User) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		BPFTelemetry: conf.BPFTelemetryConfig{HistoryWindowHours: 24, MaxItemsPerPayload: 100},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root-bpf", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "bpf-demo", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-bpf", ProjectID: project.ID, Hostname: "node-bpf",
		IP: "10.0.0.9", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	// 生产装配序：BPF 服务挂为插件入口的类型化委托。
	plugindata.SetTypedHandler(NewService())
	t.Cleanup(func() { plugindata.SetTypedHandler(nil) })
	return agent.ID, admin
}

func rfc3339(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// typedItemsOf 通过公开入口 DecodeTyped 构造归一化条目（同时覆盖分流解码）。
func typedItemsOf(t *testing.T, dataType int, entries ...[]byte) []plugindata.TypedItem {
	t.Helper()
	payload, err := plugindata.DecodeTyped(buildPluginDataBytes("ebpf_sensor", dataType, entries...))
	if err != nil {
		t.Fatalf("decode typed: %v", err)
	}
	if payload == nil {
		t.Fatalf("decode typed returned legacy payload for data_type %d", dataType)
	}
	return payload.Items
}

func histogramItem(t *testing.T, observedAt string, labels map[string]any) plugindata.TypedItem {
	t.Helper()
	obj := map[string]any{
		"schema": "bpf-event/v1", "kind": "blockio.latency", "observed_at": observedAt,
		"unit": "microseconds",
		"buckets": []any{
			map[string]any{"le": 10, "count": 2},
			map[string]any{"le": 50, "count": 6},
			map[string]any{"le": 100, "count": 10},
		},
		"resource_id": "res-node-1",
	}
	if labels != nil {
		obj["labels"] = labels
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal histogram: %v", err)
	}
	items := typedItemsOf(t, plugindata.DataTypeBPFHistogram, raw)
	if len(items) != 1 || !items[0].IsHistogram {
		t.Fatalf("histogram item = %+v", items)
	}
	return items[0]
}

func kernelEventItem(t *testing.T, observedAt string) plugindata.TypedItem {
	t.Helper()
	obj := map[string]any{
		"schema": "bpf-event/v1", "kind": "memory.oom", "observed_at": observedAt,
		"value": 1, "unit": "count",
		"labels": map[string]any{"pid": 4211, "comm": "python3"},
		"source": "manage-agent/ebpf-sensor",
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	items := typedItemsOf(t, plugindata.DataTypeBPFKernelEvent, raw)
	if len(items) != 1 || items[0].IsHistogram {
		t.Fatalf("event item = %+v", items)
	}
	return items[0]
}

// TestIngestTypedPreservesObservedAtOnSpoolReplay（验收第 3 条核心回归）：
// 模拟节点断链 30 分钟后从磁盘 spool 补发——历史事件的 observed_at 保持
// 原值（= 断链期间的发生时间），ingested_at 为入库时间，两者不互相覆盖。
func TestIngestTypedPreservesObservedAtOnSpoolReplay(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	breakAt := time.Now().UTC().Add(-30 * time.Minute)
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{kernelEventItem(t, rfc3339(breakAt))},
	}
	inserted, err := svc.IngestTyped(ctx, agentID, payload)
	if err != nil || inserted != 1 {
		t.Fatalf("ingest = %d err=%v", inserted, err)
	}
	events, err := svc.repo.ListKernelEvents(ctx, dao.EventFilter{AgentID: agentID})
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %d err=%v", len(events), err)
	}
	row := events[0]
	if !row.ObservedAt.Equal(breakAt.Truncate(time.Second)) {
		t.Fatalf("observed_at = %v, want spool time %v (must not be overwritten by ingest time)", row.ObservedAt, breakAt)
	}
	if time.Since(row.IngestedAt) > 5*time.Second {
		t.Fatalf("ingested_at = %v, should be server now", row.IngestedAt)
	}
	if row.Quality != model.BPFQualityValid || row.Severity != "critical" {
		t.Fatalf("quality/severity = %s/%s", row.Quality, row.Severity)
	}
}

// TestKernelEventIdempotentDedup（验收第 3 条）：同一事件因 agent 重试 /
// spool 补发重复上报时按 event_id 幂等去重，不产生重复告警行。
func TestKernelEventIdempotentDedup(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	observed := rfc3339(time.Now().UTC().Add(-2 * time.Minute))
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{kernelEventItem(t, observed)},
	}
	for i := 0; i < 3; i++ {
		if _, err := svc.IngestTyped(ctx, agentID, payload); err != nil {
			t.Fatalf("ingest #%d: %v", i, err)
		}
	}
	events, err := svc.repo.ListKernelEvents(ctx, dao.EventFilter{AgentID: agentID})
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %d err=%v, want 1 (dedup)", len(events), err)
	}
	duplicates := testutil.ToFloat64(ingestItems.WithLabelValues("kernel_event", "duplicate"))
	if duplicates < 2 {
		t.Fatalf("duplicate counter = %v, want >=2", duplicates)
	}
	// payload 内容不同（不同 observed_at）→ 新事件。
	shifted := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{kernelEventItem(t, rfc3339(time.Now().UTC().Add(-1*time.Minute)))},
	}
	if _, err := svc.IngestTyped(ctx, agentID, shifted); err != nil {
		t.Fatalf("shifted ingest: %v", err)
	}
	if events, _ := svc.repo.ListKernelEvents(ctx, dao.EventFilter{AgentID: agentID}); len(events) != 2 {
		t.Fatalf("events after shifted = %d, want 2", len(events))
	}
}

// TestIngestTypedFutureSkewAndHistoryWindow：时间语义边界——
// 超前未来 → stale/future_skew_exceeded；早于历史窗口 → stale/history_window_exceeded；
// 两种情况都保留原始 observed_at 且正常可查（quality 过滤）。
func TestIngestTypedFutureSkewAndHistoryWindow(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	future := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{kernelEventItem(t, rfc3339(time.Now().UTC().Add(time.Hour)))},
	}
	tooOld := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{kernelEventItem(t, rfc3339(time.Now().UTC().Add(-8*24*time.Hour)))},
	}
	if _, err := svc.IngestTyped(ctx, agentID, future); err != nil {
		t.Fatalf("future ingest: %v", err)
	}
	if _, err := svc.IngestTyped(ctx, agentID, tooOld); err != nil {
		t.Fatalf("old ingest: %v", err)
	}
	events, err := svc.repo.ListKernelEvents(ctx, dao.EventFilter{AgentID: agentID})
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %d err=%v, want 2 (stale rows kept, not silently dropped)", len(events), err)
	}
	byReason := map[string]*model.BPFKernelEvent{}
	for _, row := range events {
		if row.Quality != model.BPFQualityStale {
			t.Errorf("quality = %s, want stale", row.Quality)
		}
		byReason[row.Reason] = row
	}
	if _, ok := byReason["future_skew_exceeded"]; !ok {
		t.Errorf("missing future_skew_exceeded row: %v", byReason)
	}
	if _, ok := byReason["history_window_exceeded"]; !ok {
		t.Errorf("missing history_window_exceeded row: %v", byReason)
	}
}

// TestQueryHistogramDistribution（验收第 2 条）：直方图按时间范围 + 标签
// 归并桶分布并计算分位数；标签过滤与质量标记语义正确。
func TestQueryHistogramDistribution(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	now := time.Now().UTC()
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{
			histogramItem(t, rfc3339(now.Add(-3*time.Minute)), map[string]any{"pid": 42, "comm": "ffmpeg"}),
			histogramItem(t, rfc3339(now.Add(-1*time.Minute)), map[string]any{"pid": 7, "comm": "nginx"}),
		},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, payload); err != nil || inserted != 2 {
		t.Fatalf("ingest = %d err=%v", inserted, err)
	}

	// 全量分布：两批累计计数求和（le=100 → 20），分位数按合并分布计算。
	dist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(dist) != 1 {
		t.Fatalf("dist = %d err=%v", len(dist), err)
	}
	d := dist[0]
	if d.SampleCount != 2 || d.TotalCount != 20 || d.Unit != "microseconds" {
		t.Fatalf("summary = %+v", d)
	}
	if len(d.Buckets) != 3 || d.Buckets[2].LE != 100 || d.Buckets[2].Count != 20 {
		t.Fatalf("merged buckets = %+v", d.Buckets)
	}
	if d.P99 != 100 || d.P50 != 50 {
		t.Fatalf("quantiles = p50=%v p99=%v, want 50/100", d.P50, d.P99)
	}

	// 标签过滤：pid=42 只命中第一批。
	filtered, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		LabelFilters: []string{"pid=42"},
		From:         now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(filtered) != 1 || filtered[0].SampleCount != 1 {
		t.Fatalf("filtered = %+v err=%v", filtered, err)
	}
	if filtered[0].TotalCount != 10 {
		t.Fatalf("filtered total = %d, want 10", filtered[0].TotalCount)
	}

	// 越权节点归属：agent 不在项目时明确报错。
	other, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), AgentID: 999999,
	})
	if err == nil {
		t.Fatalf("cross-project agent query should fail, got %+v", other)
	}
}

// TestIngestTypedHistogramStaleAndSummary：直方图质量标记与汇总近似
// （count/sum/min/max 未携带时按桶保守推导）。
func TestIngestTypedHistogramStaleAndSummary(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	old := time.Now().UTC().Add(-25 * time.Hour) // 超出 24h 窗口
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{histogramItem(t, rfc3339(old), nil)},
	}
	if _, err := svc.IngestTyped(ctx, agentID, payload); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	samples, err := svc.repo.ListHistograms(ctx, dao.HistogramFilter{AgentID: agentID})
	if err != nil || len(samples) != 1 {
		t.Fatalf("samples = %d err=%v", len(samples), err)
	}
	row := samples[0]
	if row.Quality != model.BPFQualityStale || row.Reason != "history_window_exceeded" {
		t.Fatalf("quality/reason = %s/%s", row.Quality, row.Reason)
	}
	if row.TotalCount != 10 || row.P99 != 100 || row.P50 != 50 {
		t.Fatalf("summary = %+v", row)
	}
	if row.ResourceID != "res-node-1" {
		t.Fatalf("resource_id = %q (optional identity must pass through)", row.ResourceID)
	}
	buckets, err := svc.repo.ListHistogramBuckets(ctx, dao.HistogramBucketsFilter{AgentID: agentID})
	if err != nil || len(buckets) != 3 {
		t.Fatalf("bucket rows = %d err=%v", len(buckets), err)
	}
}

// TestPluginDataIngestDispatch：插件入口按 data_type 分流的端到端回归——
// 41/42 经 TypedHandler 入库；未知类型 4xx + 计数；旧 MetricsData 完全兼容。
func TestPluginDataIngestDispatch(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	svc := NewService()
	plugindata.SetTypedHandler(svc)
	ctx := context.Background()

	unknownBefore := registryCounter(t, "plugin_data_unknown_data_type_total")

	// 未知 data_type（OTLP Metrics=21）：4xx + 计数，不落库。
	unknown := buildPluginDataBytes("mystery", 21, []byte(`{"x":1}`))
	if _, err := plugindata.NewService().Ingest(ctx, agentID, unknown); err == nil {
		t.Fatal("unknown data_type must be rejected")
	}
	unknownAfter := registryCounter(t, "plugin_data_unknown_data_type_total")
	if unknownAfter != unknownBefore+1 {
		t.Fatalf("unknown counter %v -> %v, want +1", unknownBefore, unknownAfter)
	}

	// 直方图批次（data_type=41，zlib 压缩形态）经插件入口入库。
	hist := buildPluginDataBytes("ebpf_sensor", plugindata.DataTypeBPFHistogram,
		histogramEntryJSON(rfc3339(time.Now().UTC().Add(-time.Minute))))
	inserted, err := plugindata.NewService().Ingest(ctx, agentID, hist)
	if err != nil || inserted != 1 {
		t.Fatalf("histogram ingest = %d err=%v", inserted, err)
	}
	samples, _ := svc.repo.ListHistograms(ctx, dao.HistogramFilter{AgentID: agentID})
	if len(samples) != 1 {
		t.Fatalf("histogram rows = %d", len(samples))
	}

	// 内核事件（data_type=42）经插件入口入库。
	evt := buildPluginDataBytes("ebpf_sensor", plugindata.DataTypeBPFKernelEvent,
		kernelEventEntryJSON(rfc3339(time.Now().UTC().Add(-2*time.Minute))))
	if inserted, err := plugindata.NewService().Ingest(ctx, agentID, evt); err != nil || inserted != 1 {
		t.Fatalf("event ingest = %d err=%v", inserted, err)
	}
	events, _ := svc.repo.ListKernelEvents(ctx, dao.EventFilter{AgentID: agentID})
	if len(events) != 1 {
		t.Fatalf("event rows = %d", len(events))
	}
}

// TestPluginDataLegacyCompat（验收第 1 条回归）：旧 MetricsData 上报与
// 现有图表查询完全兼容——数值指标仍同时写 metric_samples。
func TestPluginDataLegacyCompat(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	plugindata.SetTypedHandler(NewService())
	ctx := context.Background()

	metric := []byte{}
	metric = appendStringField(metric, 1, "cpu_usage")
	metric = appendDoubleField(metric, 8, 8.5)
	group := appendBytesField(nil, 10, metric)
	metricsData := appendBytesField(nil, 10, group)
	legacy := buildPluginDataBytes("os_monitor", 0, metricsData)

	rows, err := plugindata.NewService().Ingest(ctx, agentID, legacy)
	if err != nil || rows != 1 {
		t.Fatalf("legacy ingest = %d err=%v", rows, err)
	}
	pluginRows, err := dao.NewPluginDataRepository().List(ctx, agentID, "os_monitor", "", "", 10)
	if err != nil || len(pluginRows) != 1 || pluginRows[0].MetricName != "cpu_usage" {
		t.Fatalf("plugin rows = %+v err=%v", pluginRows, err)
	}
	sampleRows, err := dao.NewMetricRepository().Query(ctx, projectIDOf(t, agentID), agentID,
		"cpu_usage", time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour), 10)
	if err != nil || len(sampleRows) != 1 || sampleRows[0].Value != 8.5 {
		t.Fatalf("metric samples = %+v err=%v", sampleRows, err)
	}
}

// ---- 测试助手：PluginData 外壳构造（protowire，字段号同旧 plugin.proto）----

func appendBytesField(out []byte, number int, value []byte) []byte {
	out = append(out, protowire.AppendTag(nil, protowire.Number(number), protowire.BytesType)...)
	return protowire.AppendBytes(out, value)
}

func appendStringField(out []byte, number int, value string) []byte {
	return appendBytesField(out, number, []byte(value))
}

func appendVarintField(out []byte, number int, value uint64) []byte {
	out = append(out, protowire.AppendTag(nil, protowire.Number(number), protowire.VarintType)...)
	return protowire.AppendVarint(out, value)
}

func appendDoubleField(out []byte, number int, value float64) []byte {
	out = append(out, protowire.AppendTag(nil, protowire.Number(number), protowire.Fixed64Type)...)
	return protowire.AppendFixed64(out, math.Float64bits(value))
}

func buildPluginDataBytes(plugin string, dataType int, dataEntries ...[]byte) []byte {
	out := appendStringField(nil, 1, plugin)
	out = appendStringField(out, 2, "v1.0.0-ebpf")
	out = appendVarintField(out, 10, uint64(dataType))
	for _, entry := range dataEntries {
		out = appendBytesField(out, 11, entry)
	}
	return out
}

func histogramEntryJSON(observedAt string) []byte {
	histogram := map[string]any{
		"schema": "bpf-event/v1", "kind": "blockio.latency", "observed_at": observedAt,
		"unit": "microseconds",
		"buckets": []any{
			map[string]any{"le": 10, "count": 2},
			map[string]any{"le": 50, "count": 6},
			map[string]any{"le": 100, "count": 10},
		},
		"resource_id": "res-node-1",
	}
	raw, _ := json.Marshal(histogram)
	return raw
}

func kernelEventEntryJSON(observedAt string) []byte {
	event := map[string]any{
		"schema": "bpf-event/v1", "kind": "memory.oom", "observed_at": observedAt,
		"value": 1, "unit": "count",
		"labels": map[string]any{"pid": 4211},
	}
	raw, _ := json.Marshal(event)
	return raw
}

func projectIDOf(t *testing.T, agentID uint64) uint64 {
	t.Helper()
	ctx := context.Background()
	agent, err := dao.NewAgentRepository().GetByID(ctx, agentID)
	if err != nil {
		t.Fatalf("load agent %d: %v", agentID, err)
	}
	return agent.ProjectID
}

// TestIngestTypedBackfillsAgentResourceID（issue #6 桥接点）：节点未携带
// resource_id 的条目按 agent uuid 回填（稳定标识不随 IP 漂移）；显式携带
// 的以节点为准。回填发生在指纹计算前，去重键与是否携带无关。
func TestIngestTypedBackfillsAgentResourceID(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	ctx := context.Background()

	// 内核事件（无 resource_id）→ 回填 agent uuid。
	event := kernelEventItem(t, rfc3339(time.Now().Add(-time.Minute)))
	if event.ResourceID != "" {
		t.Fatalf("fixture should lack resource_id, got %q", event.ResourceID)
	}
	svc := NewService()
	if _, err := svc.IngestTyped(ctx, agentID, &plugindata.TypedPayload{
		DataType: plugindata.DataTypeBPFKernelEvent, Plugin: "ebpf_sensor", Items: []plugindata.TypedItem{event},
	}); err != nil {
		t.Fatalf("ingest event: %v", err)
	}
	rows := dao.NewBPFTelemetryRepository()
	events, err := rows.ListKernelEvents(ctx, dao.EventFilter{AgentID: agentID, Limit: 10})
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %+v err %v", events, err)
	}
	if events[0].ResourceID != "uuid-bpf" {
		t.Fatalf("resource_id = %q want uuid-bpf", events[0].ResourceID)
	}

	// 显式 resource_id 保持节点原值。
	hist := histogramItem(t, rfc3339(time.Now().Add(-2*time.Minute)), nil)
	if hist.ResourceID != "res-node-1" {
		t.Fatalf("fixture resource_id = %q", hist.ResourceID)
	}
	if _, err := svc.IngestTyped(ctx, agentID, &plugindata.TypedPayload{
		DataType: plugindata.DataTypeBPFHistogram, Plugin: "ebpf_sensor", Items: []plugindata.TypedItem{hist},
	}); err != nil {
		t.Fatalf("ingest histogram: %v", err)
	}
	samples, err := rows.ListHistograms(ctx, dao.HistogramFilter{AgentID: agentID, Limit: 10})
	if err != nil || len(samples) != 1 {
		t.Fatalf("samples = %+v err %v", samples, err)
	}
	if samples[0].ResourceID != "res-node-1" {
		t.Fatalf("explicit resource_id overridden: %q", samples[0].ResourceID)
	}
}
