package dao

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// latestConflict 在数据库内比较采样时间，避免乱序上报或死锁重试使缓存倒退。
// 相同时间戳仍允许更正值。
func latestConflict(dialect string) clause.OnConflict {
	conflict := clause.OnConflict{
		Columns: []clause.Column{{Name: "agent_id"}, {Name: "metric"}},
	}
	if dialect == "mysql" {
		// MySQL 的 ON DUPLICATE KEY UPDATE 没有 WHERE，且赋值从左向右生效。
		// 在比较完 value、updated_at 后再写 ts，三列才能来自同一次采样。
		conflict.DoUpdates = clause.Set{
			{Column: clause.Column{Name: "value"}, Value: gorm.Expr("IF(VALUES(ts) >= ts, VALUES(value), value)")},
			{Column: clause.Column{Name: "updated_at"}, Value: gorm.Expr("IF(VALUES(ts) >= ts, VALUES(updated_at), updated_at)")},
			{Column: clause.Column{Name: "ts"}, Value: gorm.Expr("GREATEST(ts, VALUES(ts))")},
		}
	} else {
		conflict.DoUpdates = clause.AssignmentColumns([]string{"value", "updated_at", "ts"})
		conflict.Where = clause.Where{Exprs: []clause.Expression{gorm.Expr("excluded.ts >= metric_latest.ts")}}
	}
	return conflict
}

// LatestUpsert 只重试已被 InnoDB 回滚的最新值写入，避免重放原始采样。
func (r *MetricRepository) LatestUpsert(ctx context.Context, rows []*model.MetricLatest) error {
	if len(rows) == 0 {
		return nil
	}
	const batchSize = 100
	dialect := r.db.Dialector.Name()
	query := r.db.WithContext(ctx).Clauses(latestConflict(dialect))
	if dialect != "mysql" {
		return query.CreateInBatches(rows, batchSize).Error
	}

	// InnoDB 默认的可重复读会让不同节点的 upsert 在自增主键末尾争用间隙锁。
	// 只给本次缓存写使用读已提交，跨批仍然处于同一个事务。
	return retryLatestDeadlock(ctx, func() error {
		// GORM 会回填自增主键，重试时不能复用已被回滚的 ID。
		batch := make([]model.MetricLatest, len(rows))
		for i, row := range rows {
			batch[i] = *row
			batch[i].ID = 0
		}
		return query.Transaction(func(tx *gorm.DB) error {
			return tx.Session(&gorm.Session{SkipDefaultTransaction: true}).CreateInBatches(batch, batchSize).Error
		}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	})
}

func retryLatestDeadlock(ctx context.Context, write func() error) error {
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := write()
		if attempt == maxAttempts || !errors.Is(err, &mysql.MySQLError{Number: 1213}) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 15 * time.Millisecond):
		}
	}
}
