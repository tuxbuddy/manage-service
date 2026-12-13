package plugindata

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/app/bpfevent"
)

// zlibRaw 压缩一份 PluginData 原始字节（旧 agent 的 socket 形态）。
func zlibRaw(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zlib.NewWriter(&buf)
	if _, err := writer.Write(body); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	return buf.Bytes()
}

// buildPluginData 构造 PluginData 外壳：plugin(1)/version(2)/data_type(10)/data(11)。
func buildPluginData(plugin string, dataType uint64, dataEntries ...[]byte) []byte {
	out := appendStringField(nil, 1, plugin)
	out = appendStringField(out, 2, "v1.0.0-ebpf")
	out = appendVarintField(out, 10, dataType)
	for _, entry := range dataEntries {
		out = appendBytesField(out, 11, entry)
	}
	return out
}

// buildHistogramEntry 构造一份直方图批次 JSON（blockio.latency，桶分布与
// 黄金向量 histogram_batches 同构）。
func buildHistogramEntry(observedAt string) []byte {
	histogram := map[string]any{
		"schema":      "bpf-event/v1",
		"kind":        "blockio.latency",
		"observed_at": observedAt,
		"unit":        "microseconds",
		"buckets": []any{
			map[string]any{"le": 10, "count": 2},
			map[string]any{"le": 50, "count": 6},
			map[string]any{"le": 100, "count": 10},
		},
		"labels":      map[string]any{"pid": 42, "comm": "ffmpeg"},
		"resource_id": "res-node-1",
	}
	raw, _ := json.Marshal(histogram)
	return raw
}

// buildKernelEventEntry 构造一条内核事件 JSON（memory.oom）。
func buildKernelEventEntry(observedAt string) []byte {
	event := map[string]any{
		"schema":      "bpf-event/v1",
		"kind":        "memory.oom",
		"observed_at": observedAt,
		"value":       1,
		"unit":        "count",
		"labels":      map[string]any{"pid": 4211, "comm": "python3"},
		"source":      "manage-agent/ebpf-sensor",
	}
	raw, _ := json.Marshal(event)
	return raw
}

// TestDecodeTypedLegacyReturnsNil：data_type 0/1 返回 (nil, nil)——旧链路
// 回退 Decode 的 MetricsData 路径，行为不变。
func TestDecodeTypedLegacyReturnsNil(t *testing.T) {
	metric := appendDoubleField(nil, 8, 12.5)
	metric = appendStringField(metric, 1, "cpu_usage")
	group := appendBytesField(nil, 10, metric)
	metricsData := appendBytesField(nil, 10, group)

	payload := buildPluginData("os_monitor", 1, metricsData)
	typed, err := DecodeTyped(payload)
	if err != nil || typed != nil {
		t.Fatalf("legacy payload: typed=%v err=%v, want nil,nil", typed, err)
	}
	// data_type 缺省（field 10 缺失）同样走旧路径。
	out := buildPluginData("os_monitor", 0, metricsData)
	// 显式 0 也是旧路径。
	typed, err = DecodeTyped(out)
	if err != nil || typed != nil {
		t.Fatalf("unspecified payload: typed=%v err=%v", typed, err)
	}
}

// TestDecodeTypedHistogram：直方图批次解码归一化——桶展开、代表分位、
// 汇总近似与契约字段透传。
func TestDecodeTypedHistogram(t *testing.T) {
	raw := zlibRaw(t, buildPluginData("ebpf_sensor", DataTypeBPFHistogram,
		buildHistogramEntry("2026-12-12T00:00:04Z")))
	typed, err := DecodeTyped(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if typed.DataType != DataTypeBPFHistogram || typed.Plugin != "ebpf_sensor" {
		t.Fatalf("shell = %+v", typed)
	}
	if len(typed.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(typed.Items))
	}
	item := typed.Items[0]
	if !item.IsHistogram || item.Kind != "blockio.latency" || item.Unit != "microseconds" {
		t.Fatalf("item = %+v", item)
	}
	if item.ObservedAt != "2026-12-12T00:00:04Z" {
		t.Fatalf("observed_at = %q (must be preserved verbatim)", item.ObservedAt)
	}
	if item.ResourceID != "res-node-1" {
		t.Fatalf("resource_id = %q", item.ResourceID)
	}
	if len(item.Buckets) != 3 || item.Buckets[2].LE != 100 || item.Buckets[2].Count != 10 {
		t.Fatalf("buckets = %+v", item.Buckets)
	}
	summary, err := bpfevent.HistogramSummaryOf(map[string]any{
		"buckets": []any{
			map[string]any{"le": json.Number("10"), "count": json.Number("2")},
			map[string]any{"le": json.Number("50"), "count": json.Number("6")},
			map[string]any{"le": json.Number("100"), "count": json.Number("10")},
		},
	})
	if err != nil || summary.P99 != 100 {
		t.Fatalf("p99 cross-check: %+v err=%v", summary, err)
	}
	if item.P99 != 100 {
		t.Fatalf("item p99 = %v, want 100 (bucket-upper approximation)", item.P99)
	}
}

// TestDecodeTypedKernelEvent：内核事件走 ValidateEventMap 同款校验。
func TestDecodeTypedKernelEvent(t *testing.T) {
	raw := buildPluginData("ebpf_sensor", DataTypeBPFKernelEvent,
		buildKernelEventEntry("2026-12-12T00:00:05Z"))
	typed, err := DecodeTyped(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(typed.Items) != 1 {
		t.Fatalf("items = %d", len(typed.Items))
	}
	item := typed.Items[0]
	if item.IsHistogram || item.Kind != "memory.oom" || item.Value != 1 {
		t.Fatalf("item = %+v", item)
	}
	// 数组形态：一次上报多条。
	entries := "[" + string(buildKernelEventEntry("2026-12-12T00:00:05Z")) + "," +
		string(buildKernelEventEntry("2026-12-12T00:00:06Z")) + "]"
	typed, err = DecodeTyped(buildPluginData("ebpf_sensor", DataTypeBPFKernelEvent, []byte(entries)))
	if err != nil {
		t.Fatalf("array decode: %v", err)
	}
	if len(typed.Items) != 2 {
		t.Fatalf("array items = %d, want 2", len(typed.Items))
	}
}

// TestDecodeTypedRejectsUnknownAndContractViolations：未知 data_type 返回
// 可诊断错误（UnsupportedDataTypeError）；契约违规按共享错误码拒绝。
func TestDecodeTypedRejectsUnknownAndContractViolations(t *testing.T) {
	// 未知类型（OTLP Metrics=21 / TMByte=5）必须被拒绝而不是误解析。
	for _, dataType := range []uint64{5, 21, 23, 30, 99} {
		raw := buildPluginData("unknown_plugin", dataType, []byte(`{"x":1}`))
		typed, err := DecodeTyped(raw)
		var unsupported *UnsupportedDataTypeError
		if err == nil || !errorsAs(err, &unsupported) || typed != nil {
			t.Fatalf("data_type %d: err=%v typed=%v, want UnsupportedDataTypeError", dataType, err, typed)
		}
		if unsupported.DataType != int(dataType) {
			t.Fatalf("data_type %d: error carries %d", dataType, unsupported.DataType)
		}
	}
	// 契约违规：未知 kind（错误码与节点侧一致）。
	bad := buildPluginData("ebpf_sensor", DataTypeBPFKernelEvent,
		[]byte(`{"schema":"bpf-event/v1","kind":"sched.unknown","observed_at":"2026-12-12T00:00:00Z","value":1,"unit":"nanoseconds"}`))
	_, err := DecodeTyped(bad)
	if bpfevent.ErrorCode(err) != "unknown_kind" {
		t.Fatalf("unknown kind: err=%v, want unknown_kind", err)
	}
	// 契约违规：坏 observed_at。
	bad = buildPluginData("ebpf_sensor", DataTypeBPFKernelEvent,
		[]byte(`{"schema":"bpf-event/v1","kind":"memory.oom","observed_at":"2026-12-12 00:00:00","value":1,"unit":"count"}`))
	if _, err = DecodeTyped(bad); bpfevent.ErrorCode(err) != "bad_observed_at" {
		t.Fatalf("bad observed_at: err=%v", err)
	}
	// 契约违规：直方图桶上界乱序。
	bad = buildPluginData("ebpf_sensor", DataTypeBPFHistogram,
		[]byte(`{"schema":"bpf-event/v1","kind":"blockio.latency","observed_at":"2026-12-12T00:00:04Z","unit":"microseconds",`+
			`"buckets":[{"le":10,"count":1},{"le":5,"count":2}]}`))
	if _, err = DecodeTyped(bad); bpfevent.ErrorCode(err) != "histogram_le_not_ascending" {
		t.Fatalf("le not ascending: err=%v", err)
	}
}

// TestDecodeTypedCompressed：zlib 压缩形态与明文等价（旧 socket 链路）。
func TestDecodeTypedCompressed(t *testing.T) {
	plain := buildPluginData("ebpf_sensor", DataTypeBPFHistogram, buildHistogramEntry("2026-12-12T00:00:04Z"))
	compressed := zlibRaw(t, buildPluginData("ebpf_sensor", DataTypeBPFHistogram, buildHistogramEntry("2026-12-12T00:00:04Z")))
	a, errA := DecodeTyped(plain)
	b, errB := DecodeTyped(compressed)
	if errA != nil || errB != nil {
		t.Fatalf("decode err: %v / %v", errA, errB)
	}
	if a.Compressed == b.Compressed {
		t.Fatalf("compressed flag should differ: %v / %v", a.Compressed, b.Compressed)
	}
	if len(b.Items) != 1 || len(a.Items) != 1 || b.Items[0].Kind != a.Items[0].Kind {
		t.Fatalf("items mismatch: %+v / %+v", a.Items, b.Items)
	}
}

// TestDecodeTypedPayloadShapeRobustness：非 JSON data / 非对象数组明确报错。
func TestDecodeTypedPayloadShapeRobustness(t *testing.T) {
	if _, err := DecodeTyped(buildPluginData("ebpf_sensor", DataTypeBPFHistogram, []byte("not json"))); err == nil {
		t.Fatal("non-JSON data must fail")
	}
	if _, err := DecodeTyped(buildPluginData("ebpf_sensor", DataTypeBPFKernelEvent, []byte(`[1,2]`))); err == nil {
		t.Fatal("array of non-objects must fail")
	}
	// 无 data 字段：外壳合法但条目为空（空批次），不报错、0 条。
	typed, err := DecodeTyped(buildPluginData("ebpf_sensor", DataTypeBPFHistogram))
	if err != nil || len(typed.Items) != 0 {
		t.Fatalf("empty payload: items=%d err=%v", len(typed.Items), err)
	}
}

func errorsAs(err error, target **UnsupportedDataTypeError) bool {
	for err != nil {
		if e, ok := err.(*UnsupportedDataTypeError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
