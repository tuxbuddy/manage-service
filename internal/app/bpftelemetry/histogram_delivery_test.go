package bpftelemetry

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

func TestHistogramAtomicReceipt(t *testing.T) {
	for _, table := range []string{"samples", "buckets", "rollups"} {
		t.Run(table, func(t *testing.T) {
			id, _ := newBPFTestEnv(t)
			conf.GlobalConfig.BPFTelemetry.RollupEnabled = true
			s := NewService()
			item := histogramItem(t, rfc3339(time.Now().Add(-time.Second)), nil)
			payload := &plugindata.TypedPayload{Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram, Items: []plugindata.TypedItem{item}}
			post := func() (int, error) { return s.IngestTyped(context.Background(), id, payload) }
			query := func(q string) int {
				var v int
				if err := db.GetDB().Raw(q).Scan(&v).Error; err != nil {
					t.Fatal(err)
				}
				return v
			}
			counts := func() [4]int {
				return [4]int{query("SELECT count(*) FROM bpf_histogram_samples"),
					query("SELECT count(*) FROM bpf_histogram_buckets"),
					query("SELECT count(*) FROM bpf_histogram_rollups"),
					query("SELECT coalesce(sum(count),0) FROM bpf_histogram_rollups WHERE le=-1")}
			}
			if err := db.GetDB().Exec("CREATE TRIGGER stop_part BEFORE INSERT ON bpf_histogram_" + table +
				" BEGIN SELECT RAISE(ABORT,'stop part'); END").Error; err != nil {
				t.Fatal(err)
			}
			before := HistogramWrites()
			if n, err := post(); err == nil || n != 0 {
				t.Errorf("failure was acknowledged: n=%d err=%v", n, err)
			}
			if got := counts(); got != [4]int{} {
				t.Errorf("partial histogram after failure %v", got)
			}
			if err := db.GetDB().Exec("DROP TRIGGER stop_part").Error; err != nil {
				t.Fatal(err)
			}
			for i, want := range []int{1, 0, 0} {
				if n, err := post(); err != nil || n != want {
					t.Errorf("retry %d returned n=%d err=%v", i, n, err)
				}
				if got := counts(); got != [4]int{1, 3, 12, 30} {
					t.Errorf("retry %d counts %v", i, got)
				}
			}
			status := HistogramWrites()
			if !status.Rollups || status.Failed-before.Failed != 1 || status.LastFailure == nil ||
				status.Accepted-before.Accepted != 1 || status.Duplicates-before.Duplicates != 2 {
				t.Fatalf("before=%+v after=%+v", before, status)
			}
		})
	}
}

func TestHistogramRefusesPartialReceipt(t *testing.T) {
	id, _ := newBPFTestEnv(t)
	ctx := t.Context()
	svc := NewService()
	cfg := &conf.GlobalConfig.BPFTelemetry
	cfg.RollupEnabled = true
	cfg.MaxItemsPerPayload = 1
	at := rfc3339(time.Now().Add(-time.Second))
	data := &plugindata.TypedPayload{Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{histogramItem(t, at, map[string]any{"app": "one"}), histogramItem(t, at, map[string]any{"app": "two"})}}
	if n, err := svc.IngestTyped(ctx, id, data); err == nil || n != 0 {
		t.Errorf("over-limit payload was partially acknowledged: %d, %v", n, err)
	}
	var samples int64
	g := db.GetDB()
	if err := g.Table("bpf_histogram_samples").Count(&samples).Error; err != nil || samples != 0 {
		t.Errorf("over-limit request wrote %d samples: %v", samples, err)
	}
	cfg.MaxItemsPerPayload = 2
	if n, err := svc.IngestTyped(ctx, id, data); err != nil || n != 2 {
		t.Errorf("retry at limit: %d, %v", n, err)
	}
	// A duplicate from an interrupted older writer must not be
	// acknowledged just because its summary exists. Do not reconstruct
	// additive rollups from incomplete historical evidence.
	if err := g.Exec("DELETE FROM bpf_histogram_buckets WHERE id=1").Error; err != nil {
		t.Fatal(err)
	}
	if n, err := svc.IngestTyped(ctx, id, data); err == nil || n != 0 {
		t.Errorf("replay of an incomplete distribution acknowledged: %d, %v", n, err)
	}
	var sum uint64
	if err := g.Raw("SELECT sum(count) FROM bpf_histogram_rollups WHERE le=-1").Scan(&sum).Error; err != nil || sum != 60 {
		t.Errorf("changed totals on replay: %d, %v", sum, err)
	}
}

// Different batches may omit intermediate and trailing bucket bounds. The
// alert evaluator must use the same distribution as the raw evidence query.
func TestHistogramEvidenceMatchesAlertSlices(t *testing.T) {
	id, admin := newBPFTestEnv(t)
	now := time.Now().UTC().Truncate(time.Second)
	ctx := context.Background()
	svc := NewService()
	add := func(at time.Time, buckets map[float64]uint64) {
		entry := histogramItemWithBuckets(t, rfc3339(at), nil, buckets)
		if n, err := svc.IngestTyped(ctx, id, &plugindata.TypedPayload{Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram, Items: []plugindata.TypedItem{entry}}); err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	}
	add(now.Add(-5*time.Second), map[float64]uint64{10: 95, 100: 100})
	add(now.Add(-4*time.Second), map[float64]uint64{5: 5, 50: 10})
	q := HistogramQuery{ProjectID: projectIDOf(t, id), AgentID: id, Kind: "blockio.latency", From: now.Add(-time.Minute), To: now}
	raw, err := svc.QueryHistograms(ctx, admin, q)
	if err != nil || len(raw) != 1 {
		t.Fatalf("raw=%v err=%v", raw, err)
	}
	d := raw[0]
	if d.TotalCount != 110 || d.P50 != 10 || d.P95 != 50 || d.P99 != 100 {
		t.Fatalf("raw evidence=%+v", d)
	}
	batch, err := svc.AgentQuantileSeries(ctx, []uint64{id}, q.Kind, q.From, q.To, 1)
	if err != nil || len(batch) != 1 || len(batch[0].Slices) != 1 {
		t.Fatalf("series=%v err=%v", batch, err)
	}
	v := batch[0].Slices[0]
	if v.TotalCount != d.TotalCount || v.SampleCount != 2 || v.P50 != d.P50 || v.P95 != d.P95 || v.P99 != d.P99 || v.LastUnix != now.Unix()-4 {
		t.Fatalf("alert=%+v vs raw count=%d p50=%g p95=%g p99=%g", v, d.TotalCount, d.P50, d.P95, d.P99)
	}
}

// Missing intermediate rows cannot be inferred from the last counter alone.
func TestPartialHistogramCannotChangeDistributionOrRecovery(t *testing.T) {
	id, admin := newBPFTestEnv(t)
	ctx := context.Background()
	svc := NewService()
	now := time.Now().UTC().Truncate(time.Second)
	raw := &plugindata.TypedPayload{Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram, Items: []plugindata.TypedItem{
		histogramItem(t, rfc3339(now.Add(-15*time.Second)), nil),
		histogramItemWithBuckets(t, rfc3339(now.Add(-5*time.Second)), nil, map[float64]uint64{10: 4}),
	}}
	if n, err := svc.IngestTyped(ctx, id, raw); err != nil || n != 2 {
		t.Fatalf("ingest n=%d err=%v", n, err)
	}
	if err := db.GetDB().Exec("DELETE FROM bpf_histogram_buckets WHERE le=50").Error; err != nil {
		t.Fatal(err)
	}
	q := HistogramQuery{ProjectID: projectIDOf(t, id), AgentID: id, Kind: "blockio.latency", From: now.Add(-time.Minute), To: now}
	dist, err := svc.QueryHistograms(ctx, admin, q)
	if err != nil || len(dist) != 1 || !dist[0].Truncated || dist[0].IncompleteSamples != 1 || dist[0].SampleCount != 1 || dist[0].TotalCount != 4 || dist[0].P95 != 10 {
		t.Fatalf("incomplete raw window %v err=%v", dist, err)
	}
	series, err := svc.AgentQuantileSeries(ctx, []uint64{id}, q.Kind, q.From, q.To, 1)
	if err != nil || len(series) != 1 || !series[0].Slices[0].Incomplete || series[0].Slices[0].SampleCount != 0 {
		t.Fatalf("partial window used for alerting %+v err=%v", series, err)
	}
	if err := db.GetDB().Exec("DELETE FROM bpf_histogram_buckets").Error; err != nil {
		t.Fatal(err)
	}
	dist, err = svc.QueryHistograms(ctx, admin, q)
	if err != nil || len(dist) != 1 || dist[0].IncompleteSamples != 2 || dist[0].TotalCount != 0 || len(dist[0].Buckets) != 0 {
		t.Fatalf("lost all incomplete notices %v err=%v", dist, err)
	}
}

func TestHistogramRollupsDoNotBroadenFilteredScope(t *testing.T) {
	id, admin := newBPFTestEnv(t)
	ctx := context.Background()
	svc := NewService()
	cfg := &conf.GlobalConfig.BPFTelemetry
	cfg.RollupEnabled = true
	cfg.RetentionHours = 1
	cfg.Rollup1mRetentionHours = 720
	now := time.Now().UTC().Truncate(time.Minute)
	raw := &plugindata.TypedPayload{Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram}
	for i, app := range []string{"orders", "reports", "orders", "reports"} {
		at := rfc3339(now.Add(-time.Duration(i+1) * time.Minute))
		raw.Items = append(raw.Items, histogramItem(t, at, map[string]any{"app": app}))
	}
	before := HistogramWrites()
	for i, want := range []int{4, 0} {
		if n, err := svc.IngestTyped(ctx, id, raw); err != nil || n != want {
			t.Fatalf("round %d n=%d err=%v", i, n, err)
		}
	}
	status := HistogramWrites()
	if !status.Rollups || status.Accepted-before.Accepted != 4 || status.Duplicates-before.Duplicates != 4 || status.Failed != before.Failed {
		t.Fatalf("stats before=%+v after=%+v", before, status)
	}
	q := HistogramQuery{ProjectID: projectIDOf(t, id), AgentID: id, Kind: "blockio.latency", From: now.Add(-48 * time.Hour), To: now}
	dist, err := svc.QueryHistograms(ctx, admin, q)
	if err != nil || len(dist) != 1 || dist[0].Granularity != Granularity1m || dist[0].Unit != "microseconds" || dist[0].TotalCount != 40 || len(dist[0].Buckets) != 3 {
		t.Fatalf("rolled up wrong window %v err=%v", dist, err)
	}
	// Four complete minutes become four rows (three bounds and the
	// denominator) before a row budget is applied.
	totals, err := svc.repo.ListRollupBuckets(ctx, dao.RollupFilter{AgentID: id, Granularity: Granularity1m, ByAgentAndBound: true, Limit: 4})
	if err != nil || len(totals) != 4 || totals[0].LE != -1 || totals[0].Count != 40 || totals[3].TerminatedTotal != 40 {
		t.Fatalf("unexpected grouped rows %+v err=%v", totals, err)
	}
	q.LabelFilters = []string{"app=orders"}
	dist, err = svc.QueryHistograms(ctx, admin, q)
	if err != nil || len(dist) != 1 || dist[0].Granularity != GranularityRaw || dist[0].TotalCount != 20 {
		t.Fatalf("mixed filter results %v err=%v", dist, err)
	}
}

// A sparse sample can skip an intermediate LE even though another
// sample on the very same node contributes to it. Adding the cumulative
// counts by LE loses previous buckets' contributions.
func TestHistogramSparseRollupsPreserveEveryQuantile(t *testing.T) {
	id, user := newBPFTestEnv(t)
	cfg := &conf.GlobalConfig.BPFTelemetry
	cfg.RollupEnabled = true
	cfg.RetentionHours = 1
	cfg.Rollup1mRetentionHours = 3
	cfg.Rollup5mRetentionHours = 6
	cfg.Rollup1hRetentionHours = 72
	base := time.Now().UTC().Truncate(time.Hour).Add(-time.Minute)
	svc := NewService()
	ctx := t.Context()
	q := HistogramQuery{ProjectID: projectIDOf(t, id), Kind: "blockio.latency", To: base.Add(time.Minute), From: base.Add(-time.Minute)}
	rows := []plugindata.TypedItem{
		histogramItemWithBuckets(t, rfc3339(base), nil, map[float64]uint64{10: 95, 100: 100}),
		histogramItemWithBuckets(t, rfc3339(base.Add(time.Second)), nil, map[float64]uint64{5: 5, 50: 10}),
	}
	payload := &plugindata.TypedPayload{Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram, Items: rows}
	for i, want := range []int{2, 0} {
		if n, err := svc.IngestTyped(ctx, id, payload); err != nil || n != want {
			t.Fatalf("post %d got %d: %v", i, n, err)
		}
	}
	for hours, layer := range map[int]string{2: Granularity1m, 4: Granularity5m, 48: Granularity1h} {
		q.From = q.To.Add(-time.Duration(hours) * time.Hour)
		dist, err := svc.QueryHistograms(ctx, user, q)
		if err != nil || len(dist) != 1 {
			t.Fatalf("%s: %v", layer, err)
		}
		d := dist[0]
		if d.Granularity != layer || d.LegacyRollup || d.TotalCount != 110 || d.P50 != 10 || d.P95 != 50 || d.P99 != 100 || len(d.Buckets) != 4 || d.Buckets[2].Count != 105 {
			t.Errorf("sparse rollup %s: %+v", layer, d)
		}
	}
}

// The old service continues to accumulate count and terminated_total
// without bucket_delta. Mixed data must never be advertised as exact.
func TestHistogramLegacyMixedRollupAndCorruption(t *testing.T) {
	id, user := newBPFTestEnv(t)
	ctx := t.Context()
	svc := NewService()
	cfg := &conf.GlobalConfig.BPFTelemetry
	cfg.RollupEnabled = true
	cfg.RetentionHours = 1
	cfg.Rollup1mRetentionHours = 720
	base := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	q := HistogramQuery{ProjectID: projectIDOf(t, id), Kind: "blockio.latency", From: base.Add(-48 * time.Hour), To: base.Add(time.Minute)}
	add := func(at time.Time, bounds map[float64]uint64) {
		t.Helper()
		data := &plugindata.TypedPayload{Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
			Items: []plugindata.TypedItem{histogramItemWithBuckets(t, rfc3339(at), nil, bounds)}}
		if n, err := svc.IngestTyped(ctx, id, data); n != 1 || err != nil {
			t.Fatalf("post %d: %v", n, err)
		}
	}
	add(base, map[float64]uint64{10: 95, 100: 100})
	if err := db.GetDB().Exec("UPDATE bpf_histogram_rollups SET bucket_delta=0").Error; err != nil {
		t.Fatal(err)
	}
	legacy := func(total uint64) {
		t.Helper()
		dist, err := svc.QueryHistograms(ctx, user, q)
		if err != nil || len(dist) != 1 || !dist[0].LegacyRollup || dist[0].TotalCount != total || dist[0].Buckets[len(dist[0].Buckets)-1].Count != total {
			t.Fatalf("legacy total=%d %v %v", total, dist, err)
		}
	}
	legacy(100)
	add(base.Add(time.Second), map[float64]uint64{5: 5, 50: 10})
	legacy(110)
	add(base.Add(2*time.Second), map[float64]uint64{10: 7, 100: 9})
	legacy(119)
	if err := db.GetDB().Exec("DELETE FROM bpf_histogram_rollups WHERE le=50").Error; err != nil {
		t.Fatal(err)
	}
	if dist, err := svc.QueryHistograms(ctx, user, q); err == nil || len(dist) != 0 {
		t.Fatalf("partial rollup %+v %v", dist, err)
	}
	// Losing a rollup does not affect the short-window evidence.
	q.From = base.Add(-time.Minute)
	dist, err := svc.QueryHistograms(ctx, user, q)
	if err != nil || len(dist) != 1 || dist[0].LegacyRollup || dist[0].TotalCount != 119 {
		t.Fatalf("raw distribution %v %v", dist, err)
	}
}
