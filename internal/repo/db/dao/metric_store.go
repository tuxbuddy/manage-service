package dao

import (
	"context"
	"errors"
	"sort"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// InsertWithLatest stores a normal SQL packet. PostgreSQL can share one durable
// commit between the observations and their derived cache. SQLite retains its
// bounded WAL writer queue, and MySQL its separate deadlock retry boundary.
func (r *MetricRepository) InsertWithLatest(ctx context.Context, rows []*model.MetricSample) error {
	if len(rows) == 0 {
		return nil
	}
	if r.db.Name() != "postgres" {
		if err := r.Insert(ctx, rows); err != nil {
			return err
		}
		r.refreshLatest(ctx, rows)
		return nil
	}
	g := r.db.WithContext(ctx)
	write := func(tx *gorm.DB) error {
		if err := tx.CreateInBatches(rows, telemetryBatchSize).Error; err != nil {
			return err
		}
		return cachePostgres(tx, rows)
	}
	if _, nested := g.Statement.ConnPool.(gorm.TxCommitter); nested {
		if err := write(g.Session(&gorm.Session{SkipDefaultTransaction: true})); err != nil {
			return err
		}
		// Drop our savepoint before returning ownership of the outer transaction.
		return g.Exec("RELEASE SAVEPOINT tb_latest").Error
	}
	_, err := attemptWriteTransaction(g, write)
	return err
}

func (r *MetricRepository) refreshLatest(ctx context.Context, rows []*model.MetricSample) {
	if err := r.LatestUpsert(ctx, latestRows(rows)); err != nil {
		r.db.Logger.Warn(ctx, "update metric latest failed: %v", err)
	}
}

// PostgreSQL aborts a transaction on statement errors. Isolate all cache chunks
// behind a single savepoint so an unavailable cache cannot lose raw data or a
// confirmed prefix. A failed rollback is fatal; never retry the packet here.
func cachePostgres(tx *gorm.DB, rows []*model.MetricSample) error {
	if err := tx.Exec("SAVEPOINT tb_latest").Error; err != nil {
		return err
	}
	ctx := tx.Statement.Context
	repo := MetricRepository{db: tx}
	if err := repo.LatestUpsert(ctx, latestRows(rows)); err != nil {
		if rollback := tx.Exec("ROLLBACK TO SAVEPOINT tb_latest").Error; rollback != nil {
			return errors.Join(err, rollback)
		}
		tx.Logger.Warn(ctx, "update metric latest failed: %v", err)
	}
	return nil
}

func latestRows(rows []*model.MetricSample) []*model.MetricLatest {
	// 按缓存表唯一键去重。同一批可能包含多个节点，迟到的样本仍保留在原始表。
	type series struct {
		agent uint64
		name  string
	}
	seen := make(map[series]*model.MetricLatest, len(rows))
	latest := make([]*model.MetricLatest, 0, len(rows))
	now := time.Now().UTC()
	for _, row := range rows {
		epoch := row.TSUnix
		// The receipt writer operates on copies. Fallback for callers that
		// provide only TS, without mutating a packet that might be retried.
		if epoch == 0 && !row.TS.IsZero() {
			epoch = row.TS.Unix()
		}
		key := series{row.AgentID, row.Metric}
		if prev := seen[key]; prev != nil {
			if epoch > prev.TS {
				prev.Value, prev.TS = row.Value, epoch
			}
			continue
		}
		item := &model.MetricLatest{
			AgentID: row.AgentID, Metric: row.Metric,
			Value: row.Value, TS: epoch, UpdatedAt: now,
		}
		seen[key] = item
		latest = append(latest, item)
	}
	// 指标和插件并发上报时，按一致顺序获取唯一索引上的行锁。
	sort.Slice(latest, func(i, j int) bool {
		if latest[i].AgentID != latest[j].AgentID {
			return latest[i].AgentID < latest[j].AgentID
		}
		return latest[i].Metric < latest[j].Metric
	})
	return latest
}
