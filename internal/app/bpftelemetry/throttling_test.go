package bpftelemetry

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// cpuThrottlingItem 构造 cpu.throttling 内核事件条目（manage-service#47：
// manage-agent os-monitor 插件的产出形态——value=窗口节流占比、unit=percent、
// labels 带 cgroup/container 维度与三键增量）。
func cpuThrottlingItem(t *testing.T, observedAt, resourceID string, rate float64) plugindata.TypedItem {
	t.Helper()
	obj := map[string]any{
		"schema": "bpf-event/v1", "kind": "cpu.throttling", "observed_at": observedAt,
		"value": rate, "unit": "percent",
		"resource_id": resourceID,
		"labels": map[string]any{
			"cgroup":               "/kubepods/burstable/pod1/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			"container_id":         "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			"cgroup_version":       "v2",
			"nr_periods_delta":     "100",
			"nr_throttled_delta":   "35",
			"throttled_usec_delta": "12000",
		},
		"source": "manage-agent/os_monitor",
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal cpu.throttling: %v", err)
	}
	items := typedItemsOf(t, plugindata.DataTypeBPFKernelEvent, raw)
	if len(items) != 1 || items[0].IsHistogram {
		t.Fatalf("event item = %+v", items)
	}
	return items[0]
}

// TestCPUThrottlingIngestStoresCgroupDimension（判据1 控制面侧）：节流事件
// 摄取后带 cgroup/container 维度与 rate（value=占比、unit=percent），质量与
// severity 落库正确。
func TestCPUThrottlingIngestStoresCgroupDimension(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	observed := rfc3339(time.Now().UTC().Add(-time.Minute))
	payload := &plugindata.TypedPayload{
		Plugin: "os_monitor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{cpuThrottlingItem(t, observed, "res-throttle-host", 35.2)},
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
	if row.Kind != "cpu.throttling" || row.Unit != "percent" {
		t.Fatalf("kind/unit = %s/%s", row.Kind, row.Unit)
	}
	if row.Value != 35.2 {
		t.Fatalf("value = %v, want 35.2（窗口节流占比 rate）", row.Value)
	}
	if row.ResourceID != "res-throttle-host" {
		t.Fatalf("resource_id = %q", row.ResourceID)
	}
	if row.Quality != model.BPFQualityValid {
		t.Fatalf("quality = %q", row.Quality)
	}
	if row.Severity != "warning" {
		t.Fatalf("severity = %q, want warning（争用降级）", row.Severity)
	}
	var labels map[string]any
	if err := json.Unmarshal([]byte(row.LabelsJSON), &labels); err != nil {
		t.Fatalf("labels_json: %v", err)
	}
	for _, key := range []string{"cgroup", "container_id", "cgroup_version",
		"nr_periods_delta", "nr_throttled_delta", "throttled_usec_delta"} {
		if labels[key] == nil || labels[key] == "" {
			t.Fatalf("labels 缺 %s: %v", key, labels)
		}
	}
	if labels["cgroup_version"] != "v2" {
		t.Fatalf("cgroup_version = %v", labels["cgroup_version"])
	}
	// payload_json 原样透传（证据字段可追溯）。
	var payloadObj map[string]any
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payloadObj); err != nil {
		t.Fatalf("payload_json: %v", err)
	}
	if payloadObj["kind"] != "cpu.throttling" || payloadObj["schema"] != "bpf-event/v1" {
		t.Fatalf("payload_json = %v", payloadObj)
	}
}

// TestCPUThrottlingQueryByResourceID（判据2）：控制面按 resource_id +
// kind 查回节流证据；错误 resource_id 返回空。
func TestCPUThrottlingQueryByResourceID(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	observed := rfc3339(time.Now().UTC().Add(-2 * time.Minute))
	payload := &plugindata.TypedPayload{
		Plugin: "os_monitor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{cpuThrottlingItem(t, observed, "res-throttle-host", 41.0)},
	}
	if _, err := svc.IngestTyped(ctx, agentID, payload); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// 时间窗必须用 UTC（存储列按 UTC 落库，本地时区入参会串位——与既有
	// 查询用例 time.Now().UTC() 同口径）。
	utcNow := time.Now().UTC()
	rows, err := svc.QueryKernelEvents(ctx, admin, EventQuery{
		ProjectID: projectIDOf(t, agentID), ResourceID: "res-throttle-host",
		Kind: "cpu.throttling", From: utcNow.Add(-time.Hour), To: utcNow.Add(time.Minute),
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("query by resource_id = %d err=%v, want 1", len(rows), err)
	}
	if rows[0].Value != 41.0 {
		t.Fatalf("value = %v, want 41", rows[0].Value)
	}

	// 其他 resource_id → 空（资源不串味）。
	empty, err := svc.QueryKernelEvents(ctx, admin, EventQuery{
		ProjectID: projectIDOf(t, agentID), ResourceID: "res-other-host",
		Kind: "cpu.throttling", From: utcNow.Add(-time.Hour), To: utcNow.Add(time.Minute),
	})
	if err != nil || len(empty) != 0 {
		t.Fatalf("other resource = %d err=%v, want 0", len(empty), err)
	}
}

// TestThrottlingCoexistsWithOffCPUEvidence（判据3）：节流证据与 Off-CPU
// 一路证据（阻塞类直方图 blockio.latency + Off-CPU 链事件 memory.oom）在
// 同一批次摄取、同一 resource_id 同一时间窗共存可查——诊断链两路证据凑齐。
func TestThrottlingCoexistsWithOffCPUEvidence(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	now := time.Now().UTC()
	observed := rfc3339(now.Add(-time.Minute))
	// 同一批次：节流事件 + Off-CPU 链事件 + 阻塞等待直方图。
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFKernelEvent,
		Items: []plugindata.TypedItem{
			cpuThrottlingItem(t, observed, "res-coexist-host", 30.0),
			kernelEventItem(t, observed),
		},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, payload); err != nil || inserted != 2 {
		t.Fatalf("event ingest = %d err=%v", inserted, err)
	}
	histPayload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{histogramItem(t, observed, map[string]any{"pid": 42, "comm": "ffmpeg"})},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, histPayload); err != nil || inserted != 1 {
		t.Fatalf("histogram ingest = %d err=%v", inserted, err)
	}

	// 节流证据按 resource_id 命中（memory.oom 未带 resource_id，按 agent
	// uuid 回填——两路资源标识口径不同也互不干扰）。
	rows, err := svc.QueryKernelEvents(ctx, admin, EventQuery{
		ProjectID: projectIDOf(t, agentID), ResourceID: "res-coexist-host",
		Kind: "cpu.throttling", From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("throttling by resource = %d err=%v, want 1", len(rows), err)
	}
	// 同一时间窗全量：两路事件共存（去重后各一条）。
	rows, err = svc.QueryKernelEvents(ctx, admin, EventQuery{
		ProjectID: projectIDOf(t, agentID),
		From:      now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(rows) != 2 {
		t.Fatalf("coexist events = %d err=%v, want 2", len(rows), err)
	}
	kinds := map[string]bool{}
	for _, r := range rows {
		kinds[r.Kind] = true
	}
	if !kinds["cpu.throttling"] || !kinds["memory.oom"] {
		t.Fatalf("两路证据未共存: %v", kinds)
	}

	// Off-CPU 一路的阻塞直方图同窗可查（诊断链的直方图面）。
	dist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(dist) != 1 {
		t.Fatalf("off-cpu histogram = %d err=%v, want 1", len(dist), err)
	}
}
