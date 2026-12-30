package dao

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func rollupInputs(count int) []*model.MetricRollup {
	rows := make([]*model.MetricRollup, 0, 180)
	for i := range 180 {
		val := float64(i + 1)
		rows = append(rows, &model.MetricRollup{AgentID: uint64(i/30 + 1), Metric: fmt.Sprintf("metric_%02d", (i/3)%10),
			StepSec: 300, Bucket: 1800000000 + int64(i%3)*300, Cnt: int64(count), Sum: val * float64(count), Min: val, Max: val, Avg: val})
	}
	return rows
}

func verifyRollupRows(t *testing.T, got []model.MetricRollup, count int) {
	t.Helper()
	want := rollupInputs(count)
	if len(got) != len(want) {
		t.Fatalf("saved %d buckets, expected %d", len(got), len(want))
	}
	keys := make(map[[3]string]model.MetricRollup, len(got))
	key := func(r model.MetricRollup) [3]string {
		return [3]string{fmt.Sprint(r.AgentID), r.Metric, fmt.Sprint(r.Bucket)}
	}
	for _, r := range got {
		keys[key(r)] = r
	}
	for _, v := range want {
		r, ok := keys[key(*v)]
		if !ok || r.StepSec != v.StepSec || r.Cnt != v.Cnt || r.Sum != v.Sum || r.Max != v.Max || r.Min != v.Min || r.Avg != v.Avg {
			t.Fatalf("bucket changed for %v", key(*v))
		}
	}
}

func TestRollupLockOrderAcrossBatches(t *testing.T) {
	g, repo := newRollupTestDB(t)
	var inserted []model.MetricRollup
	if err := g.Callback().Create().Before("gorm:create").Register("test:rollup_order", func(tx *gorm.DB) {
		if rows, ok := tx.Statement.Dest.(*[]model.MetricRollup); ok {
			inserted = append(inserted, (*rows)...)
		}
	}); err != nil {
		t.Fatal(err)
	}
	want := rollupInputs(2)
	rows := slices.Clone(want)
	slices.Reverse(rows)
	before := slices.Clone(rows)
	if err := repo.UpsertRollups(t.Context(), rows); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rows, before) || len(inserted) != len(want) {
		t.Fatalf("input changed or unexpected insert count %d", len(inserted))
	}
	for i, row := range inserted {
		if row.AgentID != want[i].AgentID || row.Metric != want[i].Metric || row.Bucket != want[i].Bucket {
			t.Errorf("unexpected conflict order at row %d", i)
			break
		}
		if want[i].ID != 0 || !want[i].UpdatedAt.IsZero() {
			t.Fatal("caller rows changed")
		}
	}
	if err := repo.UpsertRollups(t.Context(), rollupInputs(1)); err != nil {
		t.Fatal(err)
	}
	var got []model.MetricRollup
	if err := g.Find(&got).Error; err != nil {
		t.Fatal(err)
	}
	verifyRollupRows(t, got, 2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := repo.UpsertRollups(ctx, rollupInputs(3)); err == nil {
		t.Fatal("cancellation lost")
	}
}
