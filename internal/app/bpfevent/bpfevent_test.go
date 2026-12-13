package bpfevent

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// vectorsFile 是跨语言黄金向量（真相源见 testdata/SOURCE.md）。
// manage-service 摄取侧必须与节点侧（manage-agent internal/bpfevent）、
// Rust 侧对同一份向量给出一致判定与相同错误码。
type vectorsFile struct {
	Schema           string           `json:"schema"`
	Kinds            []EventKind      `json:"kinds"`
	EventCases       []eventCase      `json:"event_cases"`
	HistogramCases   []histogramCase  `json:"histogram_cases"`
	HistogramBatches []histogramBatch `json:"histogram_batches"`
}

type eventCase struct {
	Name      string         `json:"name"`
	Expect    string         `json:"expect"`
	ErrorCode string         `json:"error_code"`
	Event     map[string]any `json:"event"`
}

type histogramCase struct {
	Name      string         `json:"name"`
	Expect    string         `json:"expect"`
	ErrorCode string         `json:"error_code"`
	Histogram map[string]any `json:"histogram"`
}

type histogramBatch struct {
	Kind        string         `json:"kind"`
	Unit        string         `json:"unit"`
	ObservedAt  string         `json:"observed_at"`
	ArtifactRef string         `json:"artifact_ref"`
	ExpectValue float64        `json:"expect_value"`
	Histogram   map[string]any `json:"histogram"`
}

func loadVectors(t *testing.T) *vectorsFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/bpf-event-vectors.json")
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	// 契约校验依赖 json.Number 保留数值形态（与 decodeObject 同口径）。
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	out := &vectorsFile{}
	if err := dec.Decode(out); err != nil {
		t.Fatalf("decode vectors: %v", err)
	}
	return out
}

// TestVectorsEventCases：事件向量全量回归——valid/invalid 判定与错误码
// 必须和 manage-agent / Rust 侧一致。
func TestVectorsEventCases(t *testing.T) {
	vectors := loadVectors(t)
	if vectors.Schema != SchemaID {
		t.Fatalf("vectors schema = %q, want %q", vectors.Schema, SchemaID)
	}
	for _, tc := range vectors.EventCases {
		raw, err := json.Marshal(tc.Event)
		if err != nil {
			t.Fatalf("%s: marshal event: %v", tc.Name, err)
		}
		err = ValidateEvent(raw)
		switch tc.Expect {
		case "valid":
			if err != nil {
				t.Errorf("%s: expected valid, got %v", tc.Name, err)
			}
		case "invalid":
			if err == nil {
				t.Errorf("%s: expected invalid (%s), got valid", tc.Name, tc.ErrorCode)
			} else if got := ErrorCode(err); got != tc.ErrorCode {
				t.Errorf("%s: error code = %q, want %q", tc.Name, got, tc.ErrorCode)
			}
		default:
			t.Errorf("%s: unknown expect %q", tc.Name, tc.Expect)
		}
	}
}

// TestVectorsHistogramCases：直方图桶规则向量全量回归（升序/单调/u64）。
func TestVectorsHistogramCases(t *testing.T) {
	vectors := loadVectors(t)
	for _, tc := range vectors.HistogramCases {
		raw, err := json.Marshal(tc.Histogram)
		if err != nil {
			t.Fatalf("%s: marshal histogram: %v", tc.Name, err)
		}
		err = ValidateHistogram(raw)
		switch tc.Expect {
		case "valid":
			if err != nil {
				t.Errorf("%s: expected valid, got %v", tc.Name, err)
			}
		case "invalid":
			if err == nil {
				t.Errorf("%s: expected invalid (%s), got valid", tc.Name, tc.ErrorCode)
			} else if got := ErrorCode(err); got != tc.ErrorCode {
				t.Errorf("%s: error code = %q, want %q", tc.Name, got, tc.ErrorCode)
			}
		default:
			t.Errorf("%s: unknown expect %q", tc.Name, tc.Expect)
		}
	}
}

// TestVectorsHistogramBatches：直方图批次代表分位（p99 桶上界近似）必须
// 与节点侧摘要一致（expect_value 即跨仓约定的代表分位）。
func TestVectorsHistogramBatches(t *testing.T) {
	vectors := loadVectors(t)
	for _, tc := range vectors.HistogramBatches {
		summary, err := HistogramSummaryOf(tc.Histogram)
		if err != nil {
			t.Errorf("%s: summary: %v", tc.Kind, err)
			continue
		}
		if summary.P99 != tc.ExpectValue {
			t.Errorf("%s: p99 = %v, want %v", tc.Kind, summary.P99, tc.ExpectValue)
		}
		buckets, err := HistogramBucketsOf(tc.Histogram)
		if err != nil || len(buckets) != summary.Buckets {
			t.Errorf("%s: buckets expand = %d/%d err=%v", tc.Kind, len(buckets), summary.Buckets, err)
		}
	}
}

// TestKindTableMatchesVectors：kind 命名表与向量里的 kinds 一致（两侧同表）。
func TestKindTableMatchesVectors(t *testing.T) {
	vectors := loadVectors(t)
	if len(vectors.Kinds) != len(EventKinds) {
		t.Fatalf("kind count = %d, vectors = %d", len(EventKinds), len(vectors.Kinds))
	}
	for i, k := range vectors.Kinds {
		if EventKinds[i].Kind != k.Kind || EventKinds[i].Unit != k.Unit {
			t.Fatalf("kind[%d] = %s/%s, vectors = %s/%s",
				i, EventKinds[i].Kind, EventKinds[i].Unit, k.Kind, k.Unit)
		}
		if _, ok := KindOf(k.Kind); !ok {
			t.Fatalf("KindOf(%s) missing", k.Kind)
		}
	}
}

// TestParseObservedAt：契约时间戳解析只接受 RFC3339 UTC 秒精度。
func TestParseObservedAt(t *testing.T) {
	if ts, ok := ParseObservedAt("2026-12-12T00:00:04Z"); !ok || ts.IsZero() {
		t.Fatalf("valid observed_at rejected: %v %v", ts, ok)
	}
	for _, bad := range []string{
		"2026-12-12T00:00:04+08:00", // 非 UTC
		"2026-12-12 00:00:04Z",      // 缺 T
		"2026-12-12T00:00:04.5Z",    // 带小数秒
		"1969-12-31T23:59:59Z",      // 早于纪元
		"",                          // 空
	} {
		if _, ok := ParseObservedAt(bad); ok {
			t.Errorf("ParseObservedAt(%q) accepted", bad)
		}
	}
}

// TestCanonicalLabels：labels 归一化按键排序，同一组标签必须产出同一指纹
// （event_id 去重依赖这一点）。
func TestCanonicalLabels(t *testing.T) {
	a := CanonicalLabels(map[string]any{"pid": 42, "comm": "ffmpeg"})
	b := CanonicalLabels(map[string]any{"comm": "ffmpeg", "pid": 42})
	if a == "" || a != b {
		t.Fatalf("canonical labels differ: %q vs %q", a, b)
	}
	if CanonicalLabels(nil) != "" {
		t.Fatal("empty labels should encode to empty string")
	}
}
