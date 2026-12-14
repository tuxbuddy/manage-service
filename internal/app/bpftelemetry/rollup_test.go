package bpftelemetry

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/bpfevent"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// rollupRetentionTable 构造按粒度查保留期（小时）的查表函数。
func rollupRetentionTable(h1m, h5m, h1h int) func(string) int {
	table := map[string]int{
		Granularity1m: h1m,
		Granularity5m: h5m,
		Granularity1h: h1h,
	}
	return func(granularity string) int { return table[granularity] }
}

// TestSelectRollupGranularityByRetention 选层策略：原始层保留期覆盖窗口 → 原始层；
// 否则取保留期能覆盖窗口的最细层；都覆盖不了 → 保留期最长的层；rollup 全关 →
// 原始层（长窗口退化为原始层查询，不返回空结果）。
func TestSelectRollupGranularityByRetention(t *testing.T) {
	defaults := rollupRetentionTable(720, 2160, 4320)
	cases := []struct {
		name   string
		window time.Duration
		raw    int
		ret    func(string) int
		want   string
	}{
		{name: "窗口未给走原始层", window: 0, raw: 720, ret: defaults, want: ""},
		{name: "窗口在原始层保留期内", window: 24 * time.Hour, raw: 720, ret: defaults, want: ""},
		{name: "原始层不清理视为无限保留", window: 365 * 24 * time.Hour, raw: 0,
			ret: defaults, want: ""},
		{name: "超原始层且 1m 层覆盖", window: 48 * time.Hour, raw: 1, ret: defaults,
			want: Granularity1m},
		{name: "1m 层不覆盖走 5m 层", window: 31 * 24 * time.Hour, raw: 1, ret: defaults,
			want: Granularity5m},
		{name: "1m/5m 都不覆盖走 1h 层", window: 100 * 24 * time.Hour, raw: 1, ret: defaults,
			want: Granularity1h},
		{name: "超出所有层保留期取保留期最长的层", window: 400 * 24 * time.Hour, raw: 1,
			ret: defaults, want: Granularity1h},
		{name: "按保留期而非固定阈值选层", window: 31 * 24 * time.Hour, raw: 1,
			ret: rollupRetentionTable(2160, 2160, 4320), want: Granularity1m},
		{name: "rollup 层全部关闭回落原始层", window: 48 * time.Hour, raw: 1,
			ret: rollupRetentionTable(0, 0, 0), want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := selectRollupGranularity(c.window, c.raw, c.ret)
			if got != c.want {
				t.Fatalf("granularity = %q, want %q", got, c.want)
			}
		})
	}
}

// TestRollupBucketStartTruncates 时间桶起点向下取整（UTC）：同一分钟内的多个
// 批次必须落到同一个桶，否则累计值会被拆散、层间口径不一致。
func TestRollupBucketStartTruncates(t *testing.T) {
	base := time.Date(2026, 3, 4, 5, 6, 37, 123456789, time.UTC)
	cases := []struct {
		granularity string
		want        time.Time
	}{
		{Granularity1m, time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)},
		{Granularity5m, time.Date(2026, 3, 4, 5, 5, 0, 0, time.UTC)},
		{Granularity1h, time.Date(2026, 3, 4, 5, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got := rollupBucketStart(base, c.granularity)
		if !got.Equal(c.want) {
			t.Fatalf("%s bucket start = %s, want %s", c.granularity, got, c.want)
		}
	}
	// 未知粒度：原值（UTC），不吞掉数据。
	if got := rollupBucketStart(base, "unknown"); !got.Equal(base.UTC()) {
		t.Fatalf("unknown granularity = %s, want %s", got, base.UTC())
	}
	// 同一分钟内的两个时刻落到同一个桶。
	same := base.Add(20 * time.Second)
	if got := rollupBucketStart(same, Granularity1m); !got.Equal(rollupBucketStart(base, Granularity1m)) {
		t.Fatalf("same-minute batches split: %s vs %s", got, rollupBucketStart(base, Granularity1m))
	}
}

// TestBuildRollupRowsLayout 行布局：每粒度一组「逐 le 分布行 + 1 行总量行」；
// 分布行 count 取批次累计值，总量行 count 取批次总样本数（分位分母）。
func TestBuildRollupRowsLayout(t *testing.T) {
	item := plugindata.TypedItem{
		Kind: "blockio.latency", ResourceID: "res-1",
		Buckets: []bpfevent.Bucket{
			{LE: 10, Count: 2}, {LE: 50, Count: 6}, {LE: 100, Count: 10},
		},
		Summaries: bpfevent.HistogramSummaries{Count: 10},
	}
	observed := time.Date(2026, 3, 4, 5, 6, 37, 0, time.UTC)
	now := observed.Add(time.Second)
	rows := buildRollupRows(7, "res-1", "blockio.latency", item, observed, now)
	if len(rows) != len(rollupGranularities)*(len(item.Buckets)+1) {
		t.Fatalf("rows = %d, want %d", len(rows), len(rollupGranularities)*(len(item.Buckets)+1))
	}
	totals := map[string]uint64{}
	for _, row := range rows {
		if row.AgentID != 7 || row.ResourceID != "res-1" || row.Kind != "blockio.latency" {
			t.Fatalf("row dimension mismatch: %+v", row)
		}
		if row.ObservedAt.IsZero() || row.IngestedAt.IsZero() {
			t.Fatalf("row timestamps missing: %+v", row)
		}
		if row.LE == model.RollupTotalLE {
			totals[row.Granularity] = row.Count
			continue
		}
		if row.Count == 0 {
			t.Fatalf("distribution row count = 0: %+v", row)
		}
	}
	for _, granularity := range rollupGranularities {
		if totals[granularity] != 10 {
			t.Fatalf("%s total = %d, want 10", granularity, totals[granularity])
		}
	}
}

// TestRollupInsertAccumulatesWithinBucket 写入幂等累加：同一时间桶内的多个
// 批次（同唯一键）按 count 累加，而不是覆盖或插入重复行。
func TestRollupInsertAccumulatesWithinBucket(t *testing.T) {
	newBPFTestEnv(t)
	ctx := context.Background()
	repo := dao.NewBPFTelemetryRepository()
	bucketStart := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	row := func(count uint64) *model.BPFHistogramRollup {
		return &model.BPFHistogramRollup{
			Granularity: Granularity1m, BucketStart: bucketStart,
			AgentID: 1, ResourceID: "res-1", Kind: "blockio.latency",
			LE: 100, Count: count, ObservedAt: bucketStart, IngestedAt: bucketStart,
		}
	}
	if err := repo.InsertRollups(ctx, []*model.BPFHistogramRollup{row(6)}); err != nil {
		t.Fatalf("insert first: %v", err)
	}
	if err := repo.InsertRollups(ctx, []*model.BPFHistogramRollup{row(4)}); err != nil {
		t.Fatalf("insert second: %v", err)
	}
	rows, err := repo.ListRollupBuckets(ctx, dao.RollupFilter{
		Granularity: Granularity1m,
		From:        bucketStart.Add(-time.Minute), To: bucketStart.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("list rollups: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1（唯一键应合并为一行）", len(rows))
	}
	if rows[0].Count != 10 {
		t.Fatalf("count = %d, want 10（同桶累加）", rows[0].Count)
	}
}

// TestRollupQueryMatchesRawQuantiles 口径一致性：同一批数据，原始层与 rollup
// 层算出的总量、桶分布与分位数必须一致（rollup 层与原始层同构）。
func TestRollupQueryMatchesRawQuantiles(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	// 打开 rollup；原始层保留期压到 1h，让 48h 窗口落到 rollup 层。
	conf.GlobalConfig.BPFTelemetry.RollupEnabled = true
	conf.GlobalConfig.BPFTelemetry.RetentionHours = 1
	conf.GlobalConfig.BPFTelemetry.Rollup1mRetentionHours = 720
	conf.GlobalConfig.BPFTelemetry.Rollup5mRetentionHours = 2160
	conf.GlobalConfig.BPFTelemetry.Rollup1hRetentionHours = 4320

	svc := NewService()
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{
			histogramItem(t, rfc3339(base.Add(10*time.Second)), map[string]any{"pid": 42}),
			histogramItem(t, rfc3339(base.Add(40*time.Second)), map[string]any{"pid": 7}),
		},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, payload); err != nil || inserted != 2 {
		t.Fatalf("ingest = %d err=%v", inserted, err)
	}

	raw, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: base.Add(-time.Minute), To: base.Add(time.Minute),
	})
	if err != nil || len(raw) != 1 {
		t.Fatalf("raw dist = %d err=%v", len(raw), err)
	}
	if raw[0].Granularity != GranularityRaw {
		t.Fatalf("raw granularity = %q, want %q", raw[0].Granularity, GranularityRaw)
	}
	roll, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: base.Add(-48 * time.Hour), To: base.Add(time.Minute),
	})
	if err != nil || len(roll) != 1 {
		t.Fatalf("rollup dist = %d err=%v", len(roll), err)
	}
	if roll[0].Granularity != Granularity1m {
		t.Fatalf("rollup granularity = %q, want %q", roll[0].Granularity, Granularity1m)
	}
	if raw[0].TotalCount != 20 || roll[0].TotalCount != raw[0].TotalCount {
		t.Fatalf("total = raw %d / rollup %d, want 20/20",
			raw[0].TotalCount, roll[0].TotalCount)
	}
	if len(raw[0].Buckets) != len(roll[0].Buckets) {
		t.Fatalf("bucket count = raw %d / rollup %d", len(raw[0].Buckets), len(roll[0].Buckets))
	}
	for i := range raw[0].Buckets {
		if raw[0].Buckets[i] != roll[0].Buckets[i] {
			t.Fatalf("bucket[%d] = raw %+v / rollup %+v",
				i, raw[0].Buckets[i], roll[0].Buckets[i])
		}
	}
	if raw[0].P50 != roll[0].P50 || raw[0].P95 != roll[0].P95 || raw[0].P99 != roll[0].P99 {
		t.Fatalf("quantiles = raw p50=%v p95=%v p99=%v / rollup p50=%v p95=%v p99=%v",
			raw[0].P50, raw[0].P95, raw[0].P99, roll[0].P50, roll[0].P95, roll[0].P99)
	}
	if roll[0].P50 != 50 || roll[0].P99 != 100 {
		t.Fatalf("rollup quantiles = p50=%v p99=%v, want 50/100", roll[0].P50, roll[0].P99)
	}

	// rollup 关闭：长窗口回落原始层（不得选到没有数据的层而返回空结果）。
	conf.GlobalConfig.BPFTelemetry.RollupEnabled = false
	fallback, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: base.Add(-48 * time.Hour), To: base.Add(time.Minute),
	})
	if err != nil || len(fallback) != 1 {
		t.Fatalf("fallback dist = %d err=%v", len(fallback), err)
	}
	if fallback[0].Granularity != GranularityRaw || fallback[0].TotalCount != 20 {
		t.Fatalf("fallback = granularity %q total %d, want %q / 20",
			fallback[0].Granularity, fallback[0].TotalCount, GranularityRaw)
	}
}

// TestRollupRetentionCleanupByLayer 分层清理：各层按自己的保留期独立清理，
// 清理某一层不影响其它层（原始层缩短后由 rollup 层承担长期留存）。
func TestRollupRetentionCleanupByLayer(t *testing.T) {
	newBPFTestEnv(t)
	ctx := context.Background()
	repo := dao.NewBPFTelemetryRepository()
	now := time.Now().UTC()
	old := now.Add(-1000 * time.Hour)
	fresh := now.Add(-10 * time.Hour)
	rows := []*model.BPFHistogramRollup{}
	for _, granularity := range rollupGranularities {
		for _, at := range []time.Time{old, fresh} {
			rows = append(rows, &model.BPFHistogramRollup{
				Granularity: granularity, BucketStart: at,
				AgentID: 1, ResourceID: "res-1", Kind: "blockio.latency",
				LE: 100, Count: 10, ObservedAt: at, IngestedAt: at,
			})
		}
	}
	if err := repo.InsertRollups(ctx, rows); err != nil {
		t.Fatalf("insert rollups: %v", err)
	}
	// 1m 层按 720h 清理：1000h 前的旧行删掉，10h 前的保留。
	removed, err := repo.DeleteRollupsBefore(ctx, Granularity1m, now.Add(-720*time.Hour))
	if err != nil {
		t.Fatalf("cleanup 1m: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	kept, err := repo.ListRollupBuckets(ctx, dao.RollupFilter{Granularity: Granularity1m})
	if err != nil {
		t.Fatalf("list 1m: %v", err)
	}
	if len(kept) != 1 || kept[0].Count != 10 {
		t.Fatalf("kept 1m rows = %+v, want 1 row", kept)
	}
	// 其它层不受影响。
	for _, granularity := range []string{Granularity5m, Granularity1h} {
		left, err := repo.ListRollupBuckets(ctx, dao.RollupFilter{Granularity: granularity})
		if err != nil {
			t.Fatalf("list %s: %v", granularity, err)
		}
		if len(left) != 2 {
			t.Fatalf("%s rows = %d, want 2（分层清理互不影响）", granularity, len(left))
		}
	}
}
