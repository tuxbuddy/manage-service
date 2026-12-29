package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRepairReceiptLatest(t *testing.T) {
	setupMigrateDB(t)
	if err := MigrateSchema(); err != nil {
		t.Fatal(err)
	}
	key := "repairReceiptLatest"
	if err := DB.Create(&model.MetricUploadReceipt{AgentID: 7, Recent: "[]"}).Error; err != nil {
		t.Fatal(err)
	}
	const base = 1700000000
	cached := []model.MetricLatest{
		{AgentID: 7, Metric: "stale", TS: base, Value: 90},
		{AgentID: 7, Metric: "expired", TS: 0, Value: 99},
		{AgentID: 7, Metric: "newer", TS: base + 200, Value: 11},
		{AgentID: 8, Metric: "stale", TS: base, Value: 3},
		{AgentID: 7, Metric: "equal", TS: base + 100, Value: 7},
	}
	add := func(id uint64, metric string, dt int64, value float64) model.MetricSample {
		return model.MetricSample{AgentID: id, Metric: metric, TS: time.Unix(base+dt, 0).UTC(), Value: value}
	}
	raw := []model.MetricSample{
		add(7, "stale", 100, 98), add(7, "stale", 100, 0), add(7, "stale", 40, 97), add(7, "newer", 8, 90),
		add(8, "stale", 150, 95), add(7, "equal", 100, 91), add(8, "expired", 25, 30),
	}
	// Include more than one repair transaction.
	for n := range 270 {
		name := fmt.Sprintf("lost_%03d", n)
		cached = append(cached, model.MetricLatest{AgentID: 7, Metric: name, Value: 11})
		raw = append(raw, add(7, name, 125, 27))
	}
	if err := DB.CreateInBatches(&cached, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := DB.CreateInBatches(&raw, 100).Error; err != nil {
		t.Fatal(err)
	}
	// A failure in a later page must not mark the repair complete.
	if err := DB.Exec("CREATE TRIGGER reject_latest BEFORE UPDATE ON metric_latest WHEN NEW.metric='lost_261' BEGIN SELECT RAISE(ABORT,'hold latest'); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := RepairData(); err == nil {
		t.Fatal("failed repair silently skipped")
	}
	if done, err := repairRecorded(key); err != nil || done {
		t.Fatalf("unexpected early ledger %v/%v", done, err)
	}
	if err := DB.Exec("DROP TRIGGER reject_latest").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := RepairData(); err != nil {
			t.Fatal(err)
		}
		if done, err := repairRecorded(key); err != nil || !done {
			t.Fatalf("repair missing %v/%v", done, err)
		}
		var out []model.MetricLatest
		if err := DB.Order("id").Find(&out).Error; err != nil || len(out) != len(cached) {
			t.Fatalf("cache %d: %v", len(out), err)
		}
		for i, c := range out {
			want := cached[i]
			if i == 0 {
				want.TS, want.Value = base+100, 0
			}
			if i >= 5 {
				want.TS, want.Value = base+125, 27
			}
			if c.TS != want.TS || c.Value != want.Value || c.AgentID != want.AgentID || c.Metric != want.Metric {
				t.Fatalf("cache index %d got %+v want %+v", i, c, want)
			}
		}
		var count int64
		if err := DB.Model(&model.MetricSample{}).Count(&count).Error; err != nil || int(count) != len(raw) {
			t.Fatalf("raw history changed: %d %v", count, err)
		}
	}
}
