package dao

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 使用独立连接持有真实写锁。deferred 让第二个事务在 INSERT 才遇到锁，
// GORM 回调在观察到第一次 BUSY 后放锁，无需依赖休眠或调度顺序。
func TestTelemetrySQLiteWriteContention(t *testing.T) {
	g, err := openTestSQLite(t, "file:"+filepath.Join(t.TempDir(), "samples.db")+"?_pragma=busy_timeout(5)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.AutoMigrate(&model.InstancePluginData{}); err != nil {
		t.Fatal(err)
	}
	lock := g.Begin()
	if err := lock.Exec("DELETE FROM instance_plugin_data").Error; err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	observed := 0
	err = g.Callback().Create().After("gorm:create").Register("test:release", func(tx *gorm.DB) {
		if !db.IsSQLiteBusy(tx.Error) {
			return
		}
		observed++
		if e := lock.Rollback().Error; e != nil {
			t.Error(e)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	start := TelemetryWriteStatus()
	sample := &model.InstancePluginData{AgentID: 1, Plugin: "os_monitor", MetricName: "cpu", TS: time.Now().UTC()}
	if err := (&PluginDataRepository{db: g}).Insert(t.Context(), []*model.InstancePluginData{sample}); err != nil {
		t.Fatal(err)
	}
	end := TelemetryWriteStatus()
	if end.Retries != start.Retries+1 || end.Recovered != start.Recovered+1 || end.Refused != start.Refused {
		t.Fatalf("unexpected retry totals: %+v -> %+v", start, end)
	}
	var n int64
	if err := g.Model(&model.InstancePluginData{}).Count(&n).Error; err != nil || n != 1 || observed != 1 || sample.ID == 0 {
		t.Fatalf("count=%d busy=%d id=%d err=%v", n, observed, sample.ID, err)
	}
}

func TestTelemetrySQLiteRetryBoundaries(t *testing.T) {
	busy := errors.New("SQLITE_BUSY")
	denied := errors.New("constraint failed")
	for _, tc := range []struct {
		name               string
		injected           error
		persistent, cancel bool
		want               error
		batches            int
	}{
		{"second_batch_rollback", busy, false, false, nil, 4},
		{"constraint", denied, false, false, denied, 2},
		{"cancel", busy, false, true, context.Canceled, 2},
		{"exhausted", busy, true, false, busy, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, repo := newMetricTestDB(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			err := g.Callback().Create().Before("gorm:create").Register("test:fail_second", func(tx *gorm.DB) {
				calls++
				if calls%2 == 0 && (calls == 2 || tc.persistent) {
					tx.AddError(tc.injected)
					if tc.cancel {
						cancel()
					}
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			ts := time.Now().UTC()
			rows := make([]*model.MetricSample, telemetryBatchSize+1)
			for i := range rows {
				rows[i] = &model.MetricSample{AgentID: 1, Metric: "cpu", Value: float64(i), TS: ts}
			}
			err = repo.Insert(ctx, rows)
			if !errors.Is(err, tc.want) || calls != tc.batches || errors.Is(err, ErrTelemetryNotWritten) != tc.persistent {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
			var n int64
			if e := g.Model(&model.MetricSample{}).Count(&n).Error; e != nil {
				t.Fatal(e)
			}
			if tc.want != nil {
				if n != 0 || rows[0].ID != 0 || rows[0].TSUnix != 0 {
					t.Fatalf("partial write count=%d first=%+v", n, rows[0])
				}
				return
			}
			if n != int64(len(rows)) {
				t.Fatalf("unexpected count %d", n)
			}
			for i, r := range rows {
				if r.ID != uint64(i+1) || r.TSUnix != ts.Unix() {
					t.Fatalf("sample[%d]=%+v", i, r)
				}
			}
		})
	}
}

// 取消请求后，database/sql 可能抢先回滚。占用唯一连接，等它归还后再
// 让 DAO 执行 Rollback，稳定覆盖 ErrTxDone 分支，无需依赖调度顺序。
func TestTelemetrySQLiteCancellationAfterAutomaticRollback(t *testing.T) {
	for _, kind := range []string{"metrics", "plugin"} {
		t.Run(kind, func(t *testing.T) {
			g, err := openTestSQLite(t, "file:"+filepath.Join(t.TempDir(), "cancel.db"))
			if err != nil {
				t.Fatal(err)
			}
			if err := g.AutoMigrate(&model.MetricSample{}, &model.InstancePluginData{}); err != nil {
				t.Fatal(err)
			}
			pool, err := g.DB()
			if err != nil {
				t.Fatal(err)
			}
			pool.SetMaxOpenConns(1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			busy := errors.New("SQLITE_BUSY")
			calls := 0
			err = g.Callback().Create().Before("gorm:create").Register("test:automatic_rollback", func(tx *gorm.DB) {
				calls++
				if calls != 2 {
					return
				}
				_ = tx.AddError(busy)
				cancel()
				barrier, stop := context.WithTimeout(t.Context(), 5*time.Second)
				defer stop()
				c, e := pool.Conn(barrier)
				if e != nil {
					t.Errorf("wait for database/sql rollback: %v", e)
					return
				}
				if e := c.Close(); e != nil {
					t.Error(e)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			ts := time.Now().UTC()
			var table any
			var firstID uint64
			if kind == "metrics" {
				rows := make([]*model.MetricSample, telemetryBatchSize+1)
				for i := range rows {
					rows[i] = &model.MetricSample{AgentID: 1, Metric: "cpu", TS: ts}
				}
				err = (&MetricRepository{db: g}).Insert(ctx, rows)
				table, firstID = rows[0], rows[0].ID
			} else {
				rows := make([]*model.InstancePluginData, telemetryBatchSize+1)
				for i := range rows {
					rows[i] = &model.InstancePluginData{AgentID: 1, Plugin: "os_monitor", MetricName: "cpu", TS: ts}
				}
				err = (&PluginDataRepository{db: g}).Insert(ctx, rows)
				table, firstID = rows[0], rows[0].ID
			}
			var count int64
			if e := g.Model(table).Count(&count).Error; e != nil {
				t.Fatal(e)
			}
			if errors.Is(err, ErrTelemetryNotWritten) || !errors.Is(err, context.Canceled) || !errors.Is(err, busy) || !errors.Is(err, sql.ErrTxDone) ||
				calls != 2 || count != 0 || firstID != 0 {
				t.Fatalf("calls=%d persisted=%d firstID=%d error=%v", calls, count, firstID, err)
			}
		})
	}
}

func TestTelemetrySQLiteNoRetryInsideOwnerTransaction(t *testing.T) {
	g, _ := newMetricTestDB(t)
	tx := g.Begin()
	defer tx.Rollback()
	var calls int
	if err := g.Callback().Create().Before("gorm:create").Register("test:busy", func(tx *gorm.DB) {
		calls++
		tx.AddError(errors.New("SQLITE_BUSY"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := (&MetricRepository{db: tx}).Insert(t.Context(), []*model.MetricSample{{Metric: "load"}}); !db.IsSQLiteBusy(err) || errors.Is(err, ErrTelemetryNotWritten) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
