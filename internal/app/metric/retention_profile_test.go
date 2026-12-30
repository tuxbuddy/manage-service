package metric

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Opt in with RETENTION_PROFILE=1. This is always a private, file-backed
// SQLite database. It never opens an environment-provided database.
func TestRetentionUpgradeProfile(t *testing.T) {
	if os.Getenv("RETENTION_PROFILE") != "1" {
		t.Skip("set RETENTION_PROFILE=1 for a measured file-backed run")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := &conf.Config{Database: conf.DatabaseConfig{Driver: "sqlite", DBName: filepath.Join(t.TempDir(), "retention.db")}, Metric: conf.MetricConfig{RawRetentionHours: 48, RetentionHours: 720, RollupIntervalSec: 60}}
	old := conf.GlobalConfig
	conf.GlobalConfig = cfg
	oldStatus := latestPurge.Load()
	t.Cleanup(func() { _ = db.Close(); conf.GlobalConfig = old; latestPurge.Store(oldStatus) })
	check(db.Init(&cfg.Database))
	check(db.Migrate())
	svc := NewService()
	conn := db.GetDB()
	measure := func(query string) int64 {
		t.Helper()
		var n int64
		check(conn.Raw(query).Row().Scan(&n))
		return n
	}
	capacity := func() map[string]int64 {
		t.Helper()
		page := measure("PRAGMA page_size")
		count := measure("PRAGMA page_count")
		free := measure("PRAGMA freelist_count")
		return map[string]int64{"page_bytes": page, "allocated_bytes": count * page, "reusable_bytes": page * free, "in_use_bytes": page * (count - free)}
	}
	result := map[string]any{"before": capacity(), "storage": "sqlite", "raw_hours": 48, "hard_hours": 720}
	const rows = 100000
	now := time.Now().UTC().Truncate(time.Hour)
	// Four non-overlapping cohorts on either side of the two cutoffs.
	started := time.Now()
	for k, age := range []int{72, 50, 47, 1} {
		for batch := 0; batch < rows/4; batch += 250 {
			part := make([]model.MetricSample, 250)
			for j := range part {
				n := batch + j
				ts := now.Add(-time.Duration(age)*time.Hour - time.Duration(n/32+1)*time.Second)
				part[j] = model.MetricSample{AgentID: uint64(1 + n%8), Metric: "container_cpu_throttled", Tags: fmt.Sprintf("container_id=canary-%02d", n%32), TS: ts, TSUnix: ts.Unix(), Value: float64(k*10 + n%7)}
			}
			check(conn.Create(&part).Error)
		}
	}
	result["seed_ms"] = time.Since(started).Milliseconds()
	result["initial_rows"] = measure("select count(*) from metric_samples")
	result["populated"] = capacity()
	started = time.Now()
	check(db.Migrate())
	check(db.VerifySchema())
	result["rerun_schema_ms"] = time.Since(started).Milliseconds()
	if n, held := svc.retentionCutoff(ctx, now, 720); !held || !n.Equal(now.Add(-720*time.Hour)) {
		t.Fatal("missing cursor shortened retention")
	}
	started = time.Now()
	// Publish actual rollups before advancing the watermark. Simulate a
	// lagging cursor first, followed by the same worker catching up.
	for range 12 {
		for _, step := range rollupStepsArr {
			check(svc.rollupAt(ctx, step, now.Unix()))
		}
	}
	result["rollup_ms"] = time.Since(started).Milliseconds()
	if n := measure("select sum(cnt) from metric_rollups where step_sec=300"); n != rows {
		t.Fatalf("rollup input count %d", n)
	}
	if n := measure("select sum(cnt) from metric_rollups where step_sec=3600"); n != rows {
		t.Fatalf("hourly rollup input count %d", n)
	}
	result["ready"] = capacity()
	for idx, age := range []time.Duration{60 * time.Hour, 10 * time.Minute} {
		setRollupCursor(t, svc, ctx, now, age)
		plan := svc.retentionPlan(ctx, now, 720)
		held := len(plan.waiting) > 0
		if held != (idx == 0) {
			t.Fatalf("unexpected retention guard at %s: cursor age=%s waiting=%v cutoff=%s", now, age, plan.waiting, plan.cutoff)
		}
		start := time.Now()
		count, err := svc.purgeScheduled(ctx, plan)
		svc.recordPurge(start, plan, count, err)
		check(err)
		if count != rows/4 || svc.StoreStatus(false).Last != nil {
			t.Fatalf("wrong count or leaked stats: %d", count)
		}
		label := []string{"guarded", "caught_up"}[idx]
		result[label] = svc.StoreStatus(true).Last
		result[label+"_capacity"] = capacity()
	}
	if n := measure("select count(*) from metric_samples"); n != rows/2 {
		t.Fatalf("unexpected survivors %d", n)
	}
	if n := samplesOlderThan(t, ctx, now.Add(-48*time.Hour)); n != 0 {
		t.Fatalf("%d expired samples left", n)
	}
	if n := measure("select sum(cnt) from metric_rollups where step_sec=300"); n != rows {
		t.Fatalf("lost rollup evidence %d", n)
	}
	count, err := svc.PurgeBefore(ctx, now.Add(-48*time.Hour))
	check(err)
	if count != 0 {
		t.Fatal("repeat not idempotent")
	}
	result["surviving_rows"] = rows / 2
	result["rolled_up_rows"] = rows
	result["hourly_rows"] = measure("select sum(cnt) from metric_rollups where step_sec=3600")
	if result["hourly_rows"] != int64(rows) {
		t.Fatal("lost hourly rollups")
	}
	result["repeat_removed"] = count
	data, err := json.Marshal(result)
	check(err)
	t.Logf("RETENTION_PROFILE_RESULT %s", data)
}
