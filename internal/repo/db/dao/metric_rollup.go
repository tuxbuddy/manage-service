package dao

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func (r *MetricRepository) rawBuckets(ctx context.Context, start, end, step int64) *gorm.DB {
	query := r.db.WithContext(ctx).Table("metric_samples AS m").
		Select(r.bucketExpr()+" AS bucket, m.agent_id, m.metric, "+
			"AVG(m.value) AS avg, MIN(m.value) AS min, MAX(m.value) AS max, "+
			"SUM(m.value) AS sum, COUNT(*) AS cnt", step, step).
		Where("m.ts_unix >= ? AND m.ts_unix < ?", start, end)
	// ts_unix 在覆盖索引的第三列（前缀 agent_id, metric），全主机汇总带不上这两个
	// 前缀，只按它过滤在 SQLite/Postgres 上是整表或整个覆盖索引扫描（#156：1480 万行
	// 的库每 5 分钟扫 16–17s）。SQLite/Postgres 用 ts 索引缩小扫描范围。
	// MySQL 则有独立的 epoch 索引。额外过滤 DATETIME 会漏掉异时区写入的行。
	if r.db.Name() != "mysql" {
		query = query.Where("m.ts >= ? AND m.ts < ?", time.Unix(start-1, 0).UTC(), time.Unix(end+1, 0).UTC())
	}
	return query.Group("bucket, m.agent_id, m.metric")
}

// AggregateRawBucketRange 汇总 [start, end) 内各主机的指标，与查询端共用整数分桶。
func (r *MetricRepository) AggregateRawBucketRange(ctx context.Context, start, end, step int64,
) ([]*model.MetricRollup, error) {
	if step <= 0 {
		return nil, fmt.Errorf("metric rollup range aggregate: step must be > 0")
	}
	var rows []*model.MetricRollup
	err := r.rawBuckets(ctx, start, end, step).Scan(&rows).Error
	return rows, err
}

// StoreRollupRange 只处理完整桶。失败后重跑同一时间段，以整桶统计值覆盖，绝不重复累加。
func (r *MetricRepository) StoreRollupRange(ctx context.Context, start, end int64, step int) error {
	width := int64(step)
	if step <= 0 || start >= end || start%width != 0 || end%width != 0 {
		return fmt.Errorf("invalid rollup range [%d, %d) for step %d", start, end, step)
	}
	if r.db.Name() == "mysql" {
		// 首次追赶时一次至多读一小时，每段独立提交，避免长事务和跨网传输原始序列。
		span := max(1, 3600/width) * width
		for start < end {
			next := min(end, start+span)
			if err := r.storeMySQLRollups(ctx, start, next, step); err != nil {
				return err
			}
			start = next
		}
		return nil
	}
	// Bound memory on initial catch-up. A long window can otherwise expand
	// to 240 complete snapshots of every active metric on every node.
	for start < end {
		next := min(end, start+12*width)
		rows, err := r.AggregateRawBucketRange(ctx, start, next, width)
		if err != nil {
			return err
		}
		if err := r.storeCompleteBuckets(ctx, rows, step, 900); err != nil {
			return err
		}
		if err := r.advanceRollup(ctx, step, next-width); err != nil {
			return err
		}
		start = next
	}
	return nil
}

func (r *MetricRepository) storeMySQLRollups(ctx context.Context, start, end int64, step int) error {
	// READ COMMITTED 只用于此 INSERT SELECT，避免对原始采样范围加共享间隙锁。
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		agg := r.rawBuckets(ctx, start, end, int64(step))
		now := time.Now().UTC()
		err := tx.Exec(`INSERT INTO metric_rollups
			(agent_id, metric, step_sec, bucket, avg, min, max, sum, cnt, updated_at)
			SELECT b.agent_id, b.metric, ?, b.bucket, b.avg, b.min, b.max, b.sum, b.cnt, ?
			FROM (?) AS b
            ORDER BY b.agent_id, b.metric, b.bucket
			ON DUPLICATE KEY UPDATE
                avg=IF(b.cnt>=metric_rollups.cnt,b.avg,metric_rollups.avg),
                min=IF(b.cnt>=metric_rollups.cnt,b.min,metric_rollups.min),
                max=IF(b.cnt>=metric_rollups.cnt,b.max,metric_rollups.max),
                sum=IF(b.cnt>=metric_rollups.cnt,b.sum,metric_rollups.sum),
                updated_at=IF(b.cnt>=metric_rollups.cnt,?,metric_rollups.updated_at),
                cnt=GREATEST(b.cnt,metric_rollups.cnt)`,
			step, now, agg, now).Error
		if err != nil {
			return err
		}
		// 游标与本批数据同事务提交，读到旧游标的副本不能回退进度。
		return tx.Exec(`INSERT INTO metric_rollup_states (step_sec, last_bucket, updated_at)
			VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE last_bucket=GREATEST(last_bucket, ?), updated_at=?`,
			step, end-int64(step), now, end-int64(step), now).Error
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// All replicas must visit the unique index in the same order. GROUP BY
// does not guarantee an order and GORM may keep earlier 90-row batches
// locked until the last statement commits.
func compareRollup(a, b *model.MetricRollup) int {
	if n := cmp.Compare(a.AgentID, b.AgentID); n != 0 {
		return n
	}
	if n := cmp.Compare(a.Metric, b.Metric); n != 0 {
		return n
	}
	if n := cmp.Compare(a.StepSec, b.StepSec); n != 0 {
		return n
	}
	return cmp.Compare(a.Bucket, b.Bucket)
}

// Both the cursor worker and retention repair own their query results.
// Keep the ordering across transaction boundaries as well as within them.
func (r *MetricRepository) storeCompleteBuckets(ctx context.Context, rows []*model.MetricRollup, step, window int) error {
	if len(rows) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, row := range rows {
		row.StepSec = step
	}
	slices.SortFunc(rows, compareRollup)
	for len(rows) > 0 {
		n := min(len(rows), window)
		if err := r.UpsertRollups(ctx, rows[:n]); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
}

// UpsertRollups 批量保存完整桶的统计快照。重复提交同一桶不改变样本数量。
func (r *MetricRepository) UpsertRollups(ctx context.Context, rows []*model.MetricRollup) error {
	if len(rows) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, row := range rows {
		if row == nil {
			return fmt.Errorf("upsert rollups: nil row")
		}
		if row.StepSec != rows[0].StepSec {
			return fmt.Errorf("upsert rollups: mixed step_sec in one batch")
		}
	}
	// This entry point does not own the caller's slice.
	if !slices.IsSortedFunc(rows, compareRollup) {
		rows = slices.Clone(rows)
		slices.SortStableFunc(rows, compareRollup)
	}
	now := time.Now().UTC()
	batch := make([]model.MetricRollup, len(rows))
	for i, row := range rows {
		batch[i] = *row
		batch[i].ID = 0
		batch[i].UpdatedAt = now
	}
	columns := []string{"avg", "min", "max", "sum", "updated_at", "cnt"}
	onConflict := clause.OnConflict{
		Columns:   []clause.Column{{Name: "agent_id"}, {Name: "metric"}, {Name: "step_sec"}, {Name: "bucket"}},
		DoUpdates: clause.AssignmentColumns(columns),
	}
	// A worker retry can start after another replica began deleting raw
	// rows. A partial replay must not shrink the completed snapshot.
	if r.db.Name() == "mysql" {
		// MySQL evaluates assignments left to right. Compare cnt before
		// assigning it, including when a second replica already wrote.
		for i, col := range columns {
			onConflict.DoUpdates[i].Value = gorm.Expr("IF(VALUES(cnt)>=cnt,VALUES(" + col + ")," + col + ")")
		}
	} else {
		onConflict.Where = clause.Where{Exprs: []clause.Expression{gorm.Expr("excluded.cnt >= metric_rollups.cnt")}}
	}
	return r.db.WithContext(ctx).Clauses(onConflict).CreateInBatches(batch, 90).Error
}
