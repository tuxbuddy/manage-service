package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

const telemetryBatchSize = 500

// SQLite WAL 仍然只有一个写者。超时后仅在尚未开始事务或已经确认回滚时
// 重试整次上报。提交出错时结果不确定，重放可能造成重复样本。
// 只用于 MetricSample / InstancePluginData，二者的写入钩子仅修改值字段。
func insertTelemetry[T any](ctx context.Context, conn *gorm.DB, rows []*T) error {
	if len(rows) == 0 {
		return nil
	}
	g := conn.WithContext(ctx)
	if g.Dialector.Name() != "sqlite" {
		return g.CreateInBatches(rows, telemetryBatchSize).Error
	}
	if _, inTx := g.Statement.ConnPool.(gorm.TxCommitter); inTx {
		// 外层事务的提交和重试由调用方管理。
		return g.CreateInBatches(rows, telemetryBatchSize).Error
	}
	// 多个采集请求共用一个 SQLite 写者。先在连接池外排队，把剩余
	// 连接留给心跳、查询和通知。独立进程的锁竞争仍由 SQLite 处理。
	pool, err := g.DB()
	if err != nil {
		return err
	}
	release, err := telemetryWriters.acquire(ctx, pool, 6*time.Second)
	if err != nil {
		return err
	}
	defer release()
	// 默认 busy_timeout 为 5s。允许一次完整超时后再排队，不无期限占用连接。
	started := time.Now()
	pending := make([]T, len(rows))
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// GORM 会回填每一批的自增 ID 和时间戳。失败批次绝不能带入下一次尝试。
		for i, row := range rows {
			if row == nil {
				return gorm.ErrInvalidData
			}
			pending[i] = *row
		}
		if attempt > 0 {
			telemetryWriters.retry()
		}
		safe, err := writeTelemetryOnce(g, pending)
		if err == nil {
			if attempt > 0 {
				telemetryWriters.recovered()
			}
			for i, row := range rows {
				*row = pending[i]
			}
			return nil
		}
		if !safe || !db.IsSQLiteBusy(err) {
			return err
		}
		if cause := ctx.Err(); cause != nil {
			return errors.Join(cause, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if attempt >= 2 || time.Since(started) >= 6*time.Second {
			return telemetryWriters.refused(err)
		}
		timer := time.NewTimer((25 * time.Millisecond) << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// 返回值 safe 仅表示能确定本次尝试没有提交。
func writeTelemetryOnce[T any](g *gorm.DB, rows []T) (safe bool, err error) {
	tx := g.Begin()
	if tx.Error != nil {
		return true, tx.Error
	}
	defer func() {
		if p := recover(); p != nil {
			tx.Rollback()
			panic(p)
		}
	}()
	writer := tx.Session(&gorm.Session{SkipDefaultTransaction: true})
	if err := writer.CreateInBatches(&rows, telemetryBatchSize).Error; err != nil {
		rollbackErr := tx.Rollback().Error
		// database/sql 会在请求取消后自行回滚，此时显式回滚可能返回
		// sql.ErrTxDone。保留取消原因和数据库错误，不能重放整批上报。
		if cause := g.Statement.Context.Err(); cause != nil {
			return false, errors.Join(cause, err, rollbackErr)
		}
		if rollbackErr != nil {
			return false, errors.Join(err, rollbackErr)
		}
		return true, err
	}
	return false, tx.Commit().Error
}
