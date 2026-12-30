package metric

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestPurgeExpiredOptInAndSealedBoundaries(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	for _, tt := range []struct {
		name       string
		enabled    bool
		raw, ttl   int
		five, hour int64
		want       int64
	}{
		{"opt-out", false, 48, 168, 300, 3600, 1},
		{"disabled", true, 48, 0, 300, 3600, 0},
		{"no-tier", true, 0, 168, 300, 3600, 1},
		{"longer-raw", true, 240, 168, 300, 3600, 1},
		{"missing-hour", true, 48, 168, 300, 0, 1},
		{"invalid-step", true, 48, 168, 301, 3600, 1},
		{"invalid-hour", true, 48, 168, 300, 3599, 1},
		{"future-hour", true, 48, 168, 300, -3600, 1},
		{"future-five", true, 48, 168, -300, 3600, 1},
		{"hour-lags", true, 48, 168, 300, 85 * 3600, 2},
		{"five-lags", true, 48, 168, 84*3600 + 300, 3600, 2},
		{"both-sealed", true, 48, 168, 300, 3600, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, _, _, agent := setup(t)
			ctx := t.Context()
			cfg := &conf.GlobalConfig.Metric
			cfg.PurgeRolledUpRaw = &tt.enabled
			cfg.RawRetentionHours = tt.raw
			cfg.RetentionHours = tt.ttl
			if !tt.enabled {
				status := svc.StoreStatus(true)
				if status.Mode != "scheduled" || status.RawHours != tt.ttl || status.Rollup5mHours == 0 {
					t.Fatalf("disabling early purge must preserve rollups and report the full window: %+v", status)
				}
			}
			for _, age := range []int{192, 96, 84, 49, 48, 1} {
				ts := now.Add(-time.Duration(age) * time.Hour)
				if err := svc.metrics.Insert(ctx, []*model.MetricSample{{AgentID: agent.ID, Metric: "tier", Value: 1, TS: ts, TSUnix: ts.Unix()}}); err != nil {
					t.Fatal(err)
				}
			}
			for step, ago := range map[int]int64{300: tt.five, 3600: tt.hour} {
				if ago != 0 {
					if err := svc.metrics.RollupStateSet(ctx, step, now.Unix()-ago); err != nil {
						t.Fatal(err)
					}
				}
			}
			count, err := svc.purgeScheduled(ctx, svc.retentionPlan(ctx, now, tt.ttl))
			if err != nil || count != tt.want {
				t.Fatalf("removed %d want %d err %v", count, tt.want, err)
			}
			var rows []model.MetricSample
			if err := db.GetDB().WithContext(ctx).Order("id").Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if int64(len(rows)) != 6-tt.want || rows[0].ID != uint64(tt.want)+1 {
				t.Fatal("retained window changed")
			}
			if count, err = svc.purgeScheduled(ctx, svc.retentionPlan(ctx, now, tt.ttl)); err != nil || count != 0 {
				t.Fatal("repeat changed rows", count, err)
			}
		})
	}
}

func TestFirstRollupCoversOriginalWindowBeforeShortening(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := t.Context()
	now := time.Unix(1800000000, 0).UTC()
	cfg := &conf.GlobalConfig.Metric
	cfg.RetentionHours = 168
	cfg.RawRetentionHours = 48
	enabled := true
	cfg.PurgeRolledUpRaw = &enabled
	ts := now.Add(-96 * time.Hour)
	if err := svc.metrics.Insert(ctx, []*model.MetricSample{{AgentID: agent.ID, Metric: "tier", Value: 42, TS: ts, TSUnix: ts.Unix()}}); err != nil {
		t.Fatal(err)
	}
	if count, err := svc.purgeScheduled(ctx, svc.retentionPlan(ctx, now, 168)); err != nil || count != 0 {
		t.Fatal("purged before backfill", count, err)
	}
	for i := 0; i < 10; i++ {
		for _, step := range rollupStepsArr {
			if err := svc.rollupAt(ctx, step, now.Unix()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if count, err := svc.purgeScheduled(ctx, svc.retentionPlan(ctx, now, 168)); err != nil || count != 1 {
		t.Fatal("sealed sample not purged", count, err)
	}
	var count int64
	if err := db.GetDB().Table("metric_rollups").Where("metric=? AND cnt=1 AND avg=42", "tier").Count(&count).Error; err != nil || count != 2 {
		t.Fatal("lost rollup", count, err)
	}
}
