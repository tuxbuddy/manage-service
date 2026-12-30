package metric

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// retentionCutoff remains available for checking the cutoff independently.
func (s *Service) retentionCutoff(ctx context.Context, now time.Time, retentionHours int) (time.Time, bool) {
	plan := s.retentionPlan(ctx, now, retentionHours)
	return plan.cutoff, len(plan.waiting) > 0
}

func TestRetentionColdUpgradeMustRollUpAllRemainingHistory(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Hour)
	// 240h is still covered by hourly retention, 72h by both layers.
	for _, h := range []int{240, 72, 51, 12} {
		ts := now.Add(-time.Duration(h)*time.Hour + time.Minute)
		if err := svc.metrics.Insert(ctx, []*model.MetricSample{{AgentID: agent.ID, Metric: "cpu_usage", Value: float64(h), TS: ts, TSUnix: ts.Unix()}}); err != nil {
			t.Fatal(err)
		}
	}
	for range 12 {
		for _, step := range []int{300, 3600} {
			if err := svc.rollupAt(ctx, step, now.Unix()); err != nil {
				t.Fatal(err)
			}
		}
	}
	cutoff, held := svc.retentionCutoff(ctx, now, 720)
	if !cutoff.Equal(now.Add(-48*time.Hour)) || held {
		t.Fatalf("unexpected cutoff=%v held=%t", cutoff, held)
	}
	if removed, err := svc.PurgeBefore(ctx, cutoff); err != nil || removed != 3 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	for _, tc := range []struct{ step, n, sum int }{{300, 3, 135}, {3600, 4, 375}} {
		var row struct{ N, S int }
		err := db.GetDB().Raw("SELECT coalesce(sum(cnt),0) AS n, coalesce(sum(sum),0) AS s FROM metric_rollups WHERE step_sec=?", tc.step).Scan(&row).Error
		if err != nil {
			t.Fatal(err)
		}
		if row.N != tc.n || row.S != tc.sum {
			t.Errorf("raw rows removed before rollup: step=%d covered=%d sum=%d want=%d/%d", tc.step, row.N, row.S, tc.n, tc.sum)
		}
	}
}

func TestRetentionWaitsForHourlyWorker(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)
	insertAgedSample(t, svc, agent, 60*time.Hour)
	if err := svc.metrics.RollupStateSet(ctx, 300, now.Add(-5*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	for _, state := range []int{0, 72} {
		if state != 0 {
			if err := svc.metrics.RollupStateSet(ctx, 3600, now.Add(-time.Duration(state)*time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
		}
		cutoff, _ := svc.retentionCutoff(ctx, now, 720)
		if cutoff.After(now.Add(-60 * time.Hour)) {
			t.Errorf("hourly state %d: would delete the unaggregated sample: cutoff=%v", state, cutoff)
		}
	}
}

func TestScheduledRetentionRepairsOldGapsAndStopsOnWriteFailure(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Hour)
	conn := db.GetDB()
	for _, age := range []int{800, 240, 72, 60, 5} {
		ts := now.Add(-time.Duration(age)*time.Hour + time.Minute)
		if err := svc.metrics.Insert(ctx, []*model.MetricSample{{AgentID: agent.ID, Metric: "cpu_usage", TS: ts, Value: float64(age)}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range rollupStepsArr {
		if err := svc.metrics.RollupStateSet(ctx, step, now.Add(-2*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	plan := svc.retentionPlan(ctx, now, 720)
	if len(plan.waiting) > 0 {
		t.Fatal(plan)
	}
	if err := conn.Exec("CREATE TRIGGER reject_hour BEFORE INSERT ON metric_rollups WHEN NEW.step_sec=3600 BEGIN SELECT RAISE(ABORT, 'unavailable'); END").Error; err != nil {
		t.Fatal(err)
	}
	if n, err := svc.purgeScheduled(ctx, plan); err == nil || n != 0 {
		t.Fatalf("deleted %d rows despite failed hourly repair: %v", n, err)
	}
	if n := samplesOlderThan(t, ctx, now); n != 5 {
		t.Fatalf("raw rows lost: %d", n)
	}
	if err := conn.Exec("DROP TRIGGER reject_hour").Error; err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{4, 0} {
		n, err := svc.purgeScheduled(ctx, plan)
		if err != nil || n != want {
			t.Fatalf("purged=%d want=%d error=%v", n, want, err)
		}
		for step, expected := range map[int]int64{300: 2, 3600: 3} {
			var covered int64
			if err := conn.Raw("SELECT SUM(cnt) FROM metric_rollups WHERE step_sec=?", step).Scan(&covered).Error; err != nil {
				t.Fatal(err)
			}
			if covered != expected {
				t.Fatalf("step=%d saved=%d want=%d", step, covered, expected)
			}
			cursor, err := svc.metrics.RollupStateGet(ctx, step)
			if err != nil || cursor == nil || cursor.LastBucket != now.Add(-2*time.Hour).Unix() {
				t.Fatalf("changed cursor %v %v", cursor, err)
			}
		}
	}
}

func TestRetentionProgressIdentifiesEachWaitingWorkerForAdmin(t *testing.T) {
	svc, _, _, _ := setup(t)
	prev := latestPurge.Load()
	t.Cleanup(func() { latestPurge.Store(prev) })
	now := time.Now().UTC().Truncate(time.Hour)
	for _, tc := range []struct {
		five, hour int
		wait       []int
		age        int
	}{
		{0, 0, []int{300, 3600}, 720}, {2, 0, []int{3600}, 720},
		{2, 80, []int{3600}, 80}, {90, 80, []int{300, 3600}, 90},
		{80, 2, []int{300}, 80}, {2, 2, nil, 48},
	} {
		for step, age := range map[int]int{300: tc.five, 3600: tc.hour} {
			if age > 0 {
				if err := svc.metrics.RollupStateSet(t.Context(), step, now.Add(-time.Duration(age)*time.Hour).Unix()); err != nil {
					t.Fatal(err)
				}
			}
		}
		plan := svc.retentionPlan(t.Context(), now, 720)
		svc.recordPurge(now, plan, 2, nil)
		receipt := svc.StoreStatus(true).Last
		if !receipt.Cutoff.Equal(now.Add(-time.Duration(tc.age)*time.Hour)) || receipt.HeldBack != (tc.wait != nil) ||
			!slices.Equal(receipt.WaitingForSteps, tc.wait) || svc.StoreStatus(false).Last != nil {
			t.Fatalf("unexpected status %+v for %+v", receipt, tc)
		}
	}
}
