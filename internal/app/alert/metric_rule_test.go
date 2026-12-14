// metric_rule_test.go 指标阈值规则族（issue #37）：比较符判定（above/below/
// growth）、证据充分性、冷却与阈值可配、证据回溯（evidence_kind → event_id +
// artifact_ref），以及 disk_health 指标经真实插件摄取链路落库后命中坏盘告警
// 的端到端路径。
package alert

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// insertMetricSample 写一个指标采样点（真实摄取路径的等价直插，用于规则
// 判定本身的单测；端到端路径见 TestDiskHealthIngestEndToEnd）。
func insertMetricSample(t *testing.T, ctx context.Context, agentID uint64,
	metric string, value float64, ts time.Time,
) {
	t.Helper()
	if err := dao.NewMetricRepository().Insert(ctx, []*model.MetricSample{
		{AgentID: agentID, Metric: metric, Value: value, TS: ts},
	}); err != nil {
		t.Fatalf("insert metric sample: %v", err)
	}
}

// TestMetricRuleValidation 指标规则创建校验：阈值必须显式为正、比较符与
// 证据 kind 的取值域、以及仅 metric 源可用的字段约束。
func TestMetricRuleValidation(t *testing.T) {
	svc, _, _, admin, project, _, _ := setup(t)
	ctx := context.Background()

	// 合法：缺省比较符 above + 缺省严重级 warning。
	rule, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "smart-uncorrectable", Source: "metric",
		Kind: "disk_health.smart.offline_uncorrectable", Threshold: 1,
	})
	if err != nil {
		t.Fatalf("create metric rule: %v", err)
	}
	if rule.Comparator != model.AlertComparatorAbove {
		t.Fatalf("default comparator = %q, want above", rule.Comparator)
	}
	if rule.Severity != "warning" {
		t.Fatalf("default severity = %q, want warning", rule.Severity)
	}

	// 合法：growth + 显式证据 kind + 显式严重级。
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "pending-growth", Source: "metric",
		Kind: "disk_health.smart.current_pending_sector", Threshold: 8,
		Comparator: "growth", EvidenceKind: "disk.smart", Severity: "critical",
	}); err != nil {
		t.Fatalf("create growth rule: %v", err)
	}

	rejects := []struct {
		name string
		in   RuleInput
	}{
		{"指标规则缺阈值", RuleInput{Name: "x", Source: "metric",
			Kind: "disk_health.hwmon.temp_c"}},
		{"指标规则负阈值", RuleInput{Name: "x", Source: "metric",
			Kind: "disk_health.hwmon.temp_c", Threshold: -1}},
		{"非法比较符", RuleInput{Name: "x", Source: "metric",
			Kind: "disk_health.hwmon.temp_c", Threshold: 45, Comparator: "delta"}},
		{"比较符出现在事件规则", RuleInput{Name: "x", Source: "event",
			Kind: "memory.oom", Comparator: "above"}},
		{"非法证据 kind", RuleInput{Name: "x", Source: "metric",
			Kind: "disk_health.smart.media_errors", Threshold: 1,
			EvidenceKind: "disk.smartxx"}},
		{"证据 kind 出现在事件规则", RuleInput{Name: "x", Source: "event",
			Kind: "memory.oom", EvidenceKind: "disk.smart"}},
		{"指标规则带分位数", RuleInput{Name: "x", Source: "metric",
			Kind: "disk_health.hwmon.temp_c", Threshold: 45, Quantile: "p99"}},
	}
	for _, tc := range rejects {
		if _, err := svc.CreateRule(ctx, admin, project.ID, tc.in); err == nil {
			t.Fatalf("%s: expected rejection", tc.name)
		}
	}
}

// TestMetricRuleAboveThreshold above 比较符：窗口最大值超阈命中，观测值 =
// 窗口最大值；未超阈不触发。
func TestMetricRuleAboveThreshold(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "uncorrectable", Source: "metric",
		Kind: "disk_health.smart.offline_uncorrectable", Threshold: 5,
		DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}

	// 窗口内两个样本，最大 3 < 5：不触发。
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.offline_uncorrectable",
		1, now.Add(-120*time.Second))
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.offline_uncorrectable",
		3, now.Add(-30*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("below threshold fired=%d", fired)
	}

	// 最大值 7 > 5：命中，观测值 = 窗口最大值。
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.offline_uncorrectable",
		7, now.Add(-10*time.Second))
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("fired=%d err=%v, want 1", fired, err)
	}
	row := latestAlert(t, ctx)
	if row.Source != model.AlertSourceMetric || row.Value != 7 {
		t.Fatalf("alert = source %q value %v", row.Source, row.Value)
	}
	if row.Severity != "warning" {
		t.Fatalf("severity = %q, want warning", row.Severity)
	}
	if row.DetailJSON == "" {
		t.Fatal("detail snapshot missing")
	}
}

// TestMetricRuleBelowThreshold below 比较符：温度跌破下限命中。
func TestMetricRuleBelowThreshold(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "temp-low", Source: "metric", Kind: "disk_health.hwmon.temp_c",
		Threshold: 5, Comparator: "below", Severity: "critical",
		DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	// 最小 8 > 5（未跌破）：不触发。
	insertMetricSample(t, ctx, agent.ID, "disk_health.hwmon.temp_c", 8,
		now.Add(-60*time.Second))
	insertMetricSample(t, ctx, agent.ID, "disk_health.hwmon.temp_c", 12,
		now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("above lower bound fired=%d", fired)
	}
	// 最小 3 < 5：命中，观测值 = 窗口最小值，严重级取规则静态值。
	insertMetricSample(t, ctx, agent.ID, "disk_health.hwmon.temp_c", 3,
		now.Add(-5*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("below lower bound should fire")
	}
	row := latestAlert(t, ctx)
	if row.Value != 3 || row.Severity != "critical" {
		t.Fatalf("alert value=%v severity=%q", row.Value, row.Severity)
	}
}

// TestMetricRuleGrowth growth 比较符：窗口内净增长超阈命中；至少需要两个
// 样本（单样本不判定增长）。
func TestMetricRuleGrowth(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "pending-growth", Source: "metric",
		Kind: "disk_health.smart.current_pending_sector", Threshold: 8,
		Comparator: "growth", DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	// 单样本：不判定增长。
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.current_pending_sector",
		100, now.Add(-30*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("single sample growth fired=%d", fired)
	}
	// 两样本但增长 4 < 8：不触发。
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.current_pending_sector",
		104, now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("small growth fired=%d", fired)
	}
	// 增长 20 > 8：命中，观测值 = 末 − 首。
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.current_pending_sector",
		120, now.Add(-2*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("growth should fire")
	}
	if row := latestAlert(t, ctx); row.Value != 20 {
		t.Fatalf("growth value = %v, want 20", row.Value)
	}
}

// TestMetricRuleNoSamples 证据充分性：窗口内无样本不判定（指标断链宁可漏报）。
func TestMetricRuleNoSamples(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "no-data", Source: "metric", Kind: "disk_health.smart.media_errors",
		Threshold: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("no samples fired=%d", fired)
	}
	// 窗口外的旧样本同样不算证据。
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.media_errors", 50,
		now.Add(-24*time.Hour))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("out-of-window sample fired=%d", fired)
	}
}

// TestMetricRuleEvidenceLinkage 证据回溯（判据 1）：配置 evidence_kind 后，
// 命中告警的 evidence 字段携带窗口内证据事件的 event_id + artifact_ref。
func TestMetricRuleEvidenceLinkage(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "smart-uncorrectable", Source: "metric",
		Kind: "disk_health.smart.offline_uncorrectable", Threshold: 1,
		EvidenceKind: "disk.smart", DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, "disk_health.smart.offline_uncorrectable",
		5, now.Add(-30*time.Second))
	// 窗口内的证据事件（带 artifact_ref）+ 窗口外的旧事件（不应挂上）。
	insertEvidenceEvent(t, ctx, agent.ID, "disk.smart", "artifact://smart/sda",
		now.Add(-60*time.Second))
	insertEvidenceEvent(t, ctx, agent.ID, "disk.smart", "artifact://smart/old",
		now.Add(-24*time.Hour))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fired=%d, want 1", fired)
	}
	row := latestAlert(t, ctx)
	if row.EvidenceJSON == "" {
		t.Fatal("evidence missing on alert instance")
	}
	if !containsAll(row.EvidenceJSON, "artifact://smart/sda", "disk.smart") {
		t.Fatalf("evidence = %s", row.EvidenceJSON)
	}
	if containsAll(row.EvidenceJSON, "artifact://smart/old") {
		t.Fatalf("out-of-window event attached: %s", row.EvidenceJSON)
	}
	// 判据 1：告警实例经查询面可回溯 evidence。
	got, err := svc.GetAlert(ctx, admin, row.ID)
	if err != nil {
		t.Fatalf("get alert: %v", err)
	}
	if !containsAll(got.EvidenceJSON, "artifact://smart/sda") {
		t.Fatalf("queried evidence = %s", got.EvidenceJSON)
	}
}

// TestMetricRuleCooldownAndThreshold 阈值可配（改阈值即改变命中）与冷却可配
// （规则 cooldown_sec 窗口内不重建告警，窗口外才重建）。
func TestMetricRuleCooldownAndThreshold(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	rule, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "kmsg-burst", Source: "metric", Kind: "disk_health.kmsg.window_io_errors",
		Threshold: 50, DurationSec: 300, CooldownSec: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, "disk_health.kmsg.window_io_errors", 60,
		now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("first fire failed")
	}
	// 人工关闭进入冷却；冷却窗口内（+60s）重复超阈被静默吸收。
	row := latestAlert(t, ctx)
	if _, err := svc.ResolveAlert(ctx, admin, row.ID); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	t60 := now.Add(60 * time.Second)
	(*clock)(t60)
	insertMetricSample(t, ctx, agent.ID, "disk_health.kmsg.window_io_errors", 99,
		t60.Add(-5*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("cooldown window fired=%d", fired)
	}
	// 冷却窗口外（+600s）才允许重建。
	t660 := now.Add(660 * time.Second)
	(*clock)(t660)
	insertMetricSample(t, ctx, agent.ID, "disk_health.kmsg.window_io_errors", 99,
		t660.Add(-5*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("after cooldown should fire")
	}
	// 阈值可配：把阈值抬到 1000 后不再命中（去重窗口外 + 新值 99 < 1000）。
	row2 := latestAlert(t, ctx)
	if _, err := svc.ResolveAlert(ctx, admin, row2.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.rules.UpdateRule(ctx, rule.ID, map[string]any{
		"threshold": float64(1000), "cooldown_sec": 0, "updated_at": t660,
	}); err != nil {
		t.Fatalf("update threshold: %v", err)
	}
	t700 := now.Add(700 * time.Second)
	(*clock)(t700)
	insertMetricSample(t, ctx, agent.ID, "disk_health.kmsg.window_io_errors", 99,
		t700.Add(-5*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("raised threshold should not fire")
	}
}

// insertEvidenceEvent 写一条带 artifact_ref 的内核证据事件（issue #37：
// disk_health 证据面 data_type=42 的等价直插；端到端路径见 ingest 测试）。
func insertEvidenceEvent(t *testing.T, ctx context.Context, agentID uint64,
	kind, artifactRef string, observedAt time.Time,
) {
	t.Helper()
	row := &model.BPFKernelEvent{
		EventID: kind + "-ev-" + observedAt.Format("150405.000000000"),
		AgentID: agentID, ResourceID: "uuid-alert-1",
		Kind: kind, Severity: "warning", Unit: "count",
		ArtifactRef: artifactRef, Quality: model.BPFQualityValid,
		ObservedAt: observedAt, IngestedAt: observedAt,
	}
	inserted, err := dao.NewBPFTelemetryRepository().InsertKernelEvent(ctx, row)
	if err != nil {
		t.Fatalf("insert evidence event: %v", err)
	}
	if !inserted {
		t.Fatalf("evidence event deduplicated (event_id=%s)", row.EventID)
	}
}

func containsAll(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if !strings.Contains(haystack, needle) {
			return false
		}
	}
	return true
}

// ---- 真实插件摄取链路的载荷构造（字段号与旧 plugin.proto 一致，见 ----
// internal/app/plugindata/decode.go；测试内联构造避免导出生产编码器） ----

func appendBytesField(out []byte, number protowire.Number, value []byte) []byte {
	out = protowire.AppendTag(out, number, protowire.BytesType)
	return protowire.AppendBytes(out, value)
}

func appendStringField(out []byte, number protowire.Number, value string) []byte {
	out = protowire.AppendTag(out, number, protowire.BytesType)
	return protowire.AppendString(out, value)
}

func appendVarintField(out []byte, number protowire.Number, value uint64) []byte {
	out = protowire.AppendTag(out, number, protowire.VarintType)
	return protowire.AppendVarint(out, value)
}

func appendDoubleField(out []byte, number protowire.Number, value float64) []byte {
	out = protowire.AppendTag(out, number, protowire.Fixed64Type)
	return protowire.AppendFixed64(out, math.Float64bits(value))
}

func appendMapEntry(key, value string) []byte {
	entry := appendStringField(nil, 1, key)
	return appendStringField(entry, 2, value)
}

// buildDiskHealthMetricsPayload 构造 disk_health 插件的旧版 MetricsData 上报
// （data_type=1）：group=disk_health，每个指标带 dev 标签。
func buildDiskHealthMetricsPayload(ts time.Time, metrics map[string]float64) []byte {
	group := appendStringField(nil, 1, "disk_health")
	for name, value := range metrics {
		metric := appendStringField(nil, 1, name)
		metric = protowire.AppendTag(metric, 2, protowire.Fixed64Type)
		metric = protowire.AppendFixed64(metric, uint64(ts.UnixNano()))
		metric = appendDoubleField(metric, 8, value)
		metric = appendBytesField(metric, 12, appendMapEntry("dev", "sda"))
		group = appendBytesField(group, 10, metric)
	}
	metricsData := protowire.AppendTag(nil, 1, protowire.Fixed64Type)
	metricsData = protowire.AppendFixed64(metricsData, uint64(ts.UnixNano()))
	metricsData = appendBytesField(metricsData, 10, group)

	plugin := appendStringField(nil, 1, "disk_health")
	plugin = appendStringField(plugin, 2, "v1")
	plugin = appendVarintField(plugin, 10, 1) // data_type = MetricsData
	return appendBytesField(plugin, 11, metricsData)
}

// buildDiskHealthEvidencePayload 构造 disk_health 证据上报（data_type=42，
// bpf-event/v1 内核事件，带 artifact_ref）。
func buildDiskHealthEvidencePayload(kind, artifactRef string, observedAt time.Time) []byte {
	event := `{"schema":"bpf-event/v1","kind":"` + kind +
		`","observed_at":"` + observedAt.UTC().Format("2006-01-02T15:04:05Z") +
		`","value":1,"unit":"count","artifact_ref":"` + artifactRef +
		`","labels":{"dev":"sda"}}`
	plugin := appendStringField(nil, 1, "disk_health")
	plugin = appendStringField(plugin, 2, "v1")
	plugin = appendVarintField(plugin, 10, 42) // data_type = bpf kernel event
	return appendBytesField(plugin, 11, []byte(event))
}

// TestDiskHealthIngestEndToEnd 端到端（判据 1）：坏盘劣化样本经真实插件
// 摄取链路（plugindata.Ingest：指标面 → metric_samples，证据面 →
// bpf_kernel_events）落库后，指标规则评估命中并产生可查询的告警实例，
// 其 evidence 字段回溯到证据事件的 event_id + artifact_ref。
func TestDiskHealthIngestEndToEnd(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)

	// 装配类型化遥测委托（与生产 services.Init 同装配序；测试结束解绑，
	// 避免其他用例拿到本用例的 DB 句柄）。
	plugindata.SetTypedHandler(bpftelemetry.NewService())
	t.Cleanup(func() { plugindata.SetTypedHandler(nil) })

	ingest := plugindata.NewService()

	// 1) 指标面：SMART 不可纠正扇区劣化到 6（阈值 5 之上）。
	metricsPayload := buildDiskHealthMetricsPayload(now.Add(-30*time.Second), map[string]float64{
		"disk_health.smart.offline_uncorrectable":  6,
		"disk_health.smart.current_pending_sector": 42,
	})
	if _, err := ingest.Ingest(ctx, agent.ID, metricsPayload); err != nil {
		t.Fatalf("ingest disk_health metrics: %v", err)
	}
	// 落库可查：metric_samples 内有该指标样本。
	series, err := dao.NewMetricRepository().QueryByAgents(ctx, []uint64{agent.ID},
		"disk_health.smart.offline_uncorrectable", now.Add(-time.Hour), now, 100)
	if err != nil || len(series) != 1 {
		t.Fatalf("metric_samples rows=%d err=%v, want 1", len(series), err)
	}
	if series[0].Value != 6 {
		t.Fatalf("sample value = %v, want 6", series[0].Value)
	}

	// 2) 证据面：disk.smart 证据记录（artifact_ref 指向盘片取证产物）。
	evidencePayload := buildDiskHealthEvidencePayload("disk.smart",
		"artifact://smart/sda", now.Add(-60*time.Second))
	if _, err := ingest.Ingest(ctx, agent.ID, evidencePayload); err != nil {
		t.Fatalf("ingest disk_health evidence: %v", err)
	}

	// 3) 规则评估：超阈命中，证据可回溯。
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "bad-disk", Source: "metric",
		Kind: "disk_health.smart.offline_uncorrectable", Threshold: 5,
		EvidenceKind: "disk.smart", DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("fired=%d err=%v, want 1", fired, err)
	}
	row := latestAlert(t, ctx)
	if row.Kind != "disk_health.smart.offline_uncorrectable" ||
		row.Source != model.AlertSourceMetric || row.Value != 6 {
		t.Fatalf("alert = kind %q source %q value %v", row.Kind, row.Source, row.Value)
	}
	if row.EvidenceJSON == "" || !containsAll(row.EvidenceJSON,
		"artifact://smart/sda", "disk.smart") {
		t.Fatalf("evidence = %s", row.EvidenceJSON)
	}
	// 判据 1：告警实例经查询面可查且 evidence 可回溯。
	got, err := svc.GetAlert(ctx, admin, row.ID)
	if err != nil {
		t.Fatalf("get alert: %v", err)
	}
	if got.EvidenceJSON == row.EvidenceJSON {
		return
	}
	t.Fatalf("evidence not queryable: %s", got.EvidenceJSON)
}
