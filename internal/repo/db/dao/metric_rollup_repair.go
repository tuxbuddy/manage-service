package dao

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// FirstSampleSince uses the same time basis as rawBuckets and retention.
// A missing sample is different from a failed query.
func (r *MetricRepository) FirstSampleSince(ctx context.Context, from time.Time) (time.Time, error) {
	var row model.MetricSample
	if r.db.Name() == "mysql" {
		err := r.db.WithContext(ctx).Select("ts_unix").Where("ts_unix >= ?", max(from.Unix(), 1)).
			Order("ts_unix").Limit(1).Find(&row).Error
		if err != nil || row.TSUnix == 0 {
			return time.Time{}, err
		}
		return time.Unix(row.TSUnix, 0).UTC(), nil
	}
	err := r.db.WithContext(ctx).Select("ts").Where("ts >= ?", from.UTC()).Order("ts").Limit(1).Find(&row).Error
	return row.TS.UTC(), err
}

// LastSampleID bounds this pass. Newly arriving late samples must not be
// deleted on the strength of an earlier scan.
func (r *MetricRepository) LastSampleID(ctx context.Context) (uint64, error) {
	var last uint64
	err := r.db.WithContext(ctx).Model(&model.MetricSample{}).Select("COALESCE(MAX(id),0)").Scan(&last).Error
	return last, err
}

// RepairRollupHour checks an hour before scheduled deletion, without moving
// either normal worker's cursor. A legacy cursor alone cannot prove coverage:
// the pre-upgrade worker could start after the oldest raw row, or a late
// batch could have arrived behind the cursor. Only transfer deficient buckets.
// rawBuckets bounds each query using the corresponding time index.
func (r *MetricRepository) RepairRollupHour(ctx context.Context, start int64, step int) error {
	if start%3600 != 0 || (step != 300 && step != 3600) {
		return fmt.Errorf("invalid repair window: %d, step %d", start, step)
	}
	q := r.rawBuckets(ctx, start, start+3600, int64(step))
	var rows []*model.MetricRollup
	err := r.db.WithContext(ctx).Table("(?) AS a", q).Select("a.*").
		Joins("LEFT JOIN metric_rollups AS prior ON prior.agent_id=a.agent_id AND prior.metric=a.metric AND prior.step_sec=? AND prior.bucket=a.bucket", step).
		Where("prior.cnt IS NULL OR prior.cnt < a.cnt").Scan(&rows).Error
	if err != nil {
		return err
	}
	for _, row := range rows {
		row.StepSec = step
	}
	// A competing replica may already have repaired and partly pruned this
	// hour. Never shrink an existing complete bucket to the remaining rows.
	for len(rows) > 0 {
		n := min(len(rows), 90)
		if err := r.UpsertRollups(ctx, rows[:n]); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
}

// A delayed worker must not move the PostgreSQL/SQLite cursor backwards.
// MySQL advances it in the same transaction as INSERT SELECT.
func (r *MetricRepository) advanceRollup(ctx context.Context, step int, last int64) error {
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "step_sec"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_bucket", "updated_at"}),
		Where:     clause.Where{Exprs: []clause.Expression{gorm.Expr("metric_rollup_states.last_bucket < ?", last)}},
	}).Create(&model.MetricRollupState{StepSec: step, LastBucket: last, UpdatedAt: time.Now().UTC()}).Error
}
