package bpftelemetry

import "testing"

// TestTargetOrderMatchesNearestRank 目标序必须等于最近秩定义的 ceil(total × q)：
// 乘积为整数时取该整数，非整数时向上取整。与节点侧 manage-agent
// internal/bpfevent 的 `HistogramSummaryOf` 同口径（ADR-0002 §决策 2）。
func TestTargetOrderMatchesNearestRank(t *testing.T) {
	cases := []struct {
		total uint64
		q     float64
		want  uint64
	}{
		{10, 0.3, 3},      // float64(10)*0.3 精确等于 3
		{10, 0.7, 7},      // 精确等于 7
		{100, 0.99, 99},   // 精确等于 99
		{1000, 0.95, 950}, // 精确等于 950
		{7, 0.5, 4},       // 3.5 非整数 → 向上取整 4
		{1, 0.99, 1},
		{15, 0.5, 8}, // 7.5 → 8（既有用例口径不变）
		{3, 0.1, 1},  // 0.30000000000000004441 → ceil 1
	}
	for _, c := range cases {
		if got := targetOrder(c.total, c.q); got != c.want {
			t.Errorf("targetOrder(%d, %v) = %d, want %d", c.total, c.q, got, c.want)
		}
	}
}

// TestQuantilesUsesTargetOrder 分位取值按目标序选桶：10 桶均匀分布
// （每档 1 个样本）时 P50 = 第 5 档、P95/P99 = 第 10 档。
func TestQuantilesUsesTargetOrder(t *testing.T) {
	buckets := make([]BucketPoint, 0, 10)
	for i := 1; i <= 10; i++ {
		buckets = append(buckets, BucketPoint{LE: float64(i), Count: uint64(i)})
	}
	p50, p95, p99 := quantiles(buckets, 10)
	if p50 != 5 || p95 != 10 || p99 != 10 {
		t.Fatalf("quantiles = %v/%v/%v, want 5/10/10", p50, p95, p99)
	}
}
