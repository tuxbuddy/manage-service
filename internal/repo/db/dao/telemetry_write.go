package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

const telemetryBatchSize = 500

// ErrSQLiteWriteNotCommitted marks an exhausted control-plane write only
// when every attempt failed before BEGIN or was explicitly rolled back.
// A busy COMMIT or a failed rollback must never carry this marker.
var ErrSQLiteWriteNotCommitted = errors.New("sqlite write not committed")

// Raw tables are append-only. Check cardinality inside the same transaction,
// even for a single chunk and even when the default GORM transaction is off.
// Only publish generated IDs after a confirmed commit. An outer transaction
// owns its rollback and must not receive a request-level retry marker.
func insertTelemetry[T any](ctx context.Context, conn *gorm.DB, rows []*T, part writePart, after func(*gorm.DB) error) error {
	if len(rows) == 0 {
		return nil
	}
	g := conn.WithContext(ctx)
	insert := func(tx *gorm.DB, batch any) error {
		if err := exactInsert(tx, part, batch, len(rows)); err != nil {
			return err
		}
		if after != nil {
			return after(tx)
		}
		return nil
	}
	if _, nested := g.Statement.ConnPool.(gorm.TxCommitter); nested {
		return insert(g.Session(&gorm.Session{SkipDefaultTransaction: true}), rows)
	}
	var pending []T
	write := func() (bool, error) {
		if pending == nil {
			pending = make([]T, len(rows))
		}
		for i, row := range rows {
			if row == nil {
				return false, gorm.ErrInvalidData
			}
			pending[i] = *row
		}
		return rawBatchOutcome(attemptWriteTransaction(g, func(tx *gorm.DB) error {
			return insert(tx, &pending)
		}))
	}
	var err error
	if g.Dialector.Name() == "sqlite" {
		err = withSQLiteWriter(ctx, g, write)
	} else {
		_, err = write()
	}
	if err == nil {
		for i, row := range rows {
			*row = pending[i]
		}
	}
	return err
}

// withSQLiteWriter serializes a complete transaction and only retries after a
// confirmed non-commit. The callback controls whether a retry would be safe.
func withSQLiteWriter(ctx context.Context, g *gorm.DB, write func() (bool, error)) error {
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
	return retrySQLiteWrite(ctx, &telemetryWriters, write)
}

// retrySQLiteWrite only replays a known non-commit. Control-plane operations
// pass nil so that their contention does not count as refused telemetry.
func retrySQLiteWrite(ctx context.Context, counters *sqliteWriters, write func() (bool, error)) error {
	// 默认 busy_timeout 为 5s。允许一次完整超时后再排队，不无期限占用连接。
	started := time.Now()
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 && counters != nil {
			counters.retry()
		}
		safe, err := write()
		if err == nil {
			if attempt > 0 && counters != nil {
				counters.recovered()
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
			if counters != nil {
				return counters.refused(err)
			}
			return errors.Join(ErrSQLiteWriteNotCommitted, err)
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
func attemptWriteTransaction(g *gorm.DB, write func(*gorm.DB) error) (safe bool, err error) {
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
	if err := write(writer); err != nil {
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
