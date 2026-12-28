package dao

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func waitForQueued(t *testing.T, writers *sqliteWriters, n int) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for writers.snapshot().Waiting != n {
		if time.Now().After(until) {
			t.Fatalf("waiting=%d want %d", writers.snapshot().Waiting, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTelemetrySQLiteQueueIsolationAndRelease(t *testing.T) {
	ctx := t.Context()
	var writers sqliteWriters
	var a, b sql.DB
	release, err := writers.acquire(ctx, &a, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Another pool must not wait even if the first database is locked.
	free, err := writers.acquire(ctx, &b, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	free()
	if _, err := writers.acquire(ctx, &a, 0); !errors.Is(err, ErrTelemetryNotWritten) {
		t.Fatalf("admission timeout %v", err)
	}
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		next, err := writers.acquire(wait, &a, time.Minute)
		if err == nil {
			next()
		}
		done <- err
	}()
	waitForQueued(t, &writers, 1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || errors.Is(err, ErrTelemetryNotWritten) {
		t.Fatal(err)
	}
	if _, err := writers.acquire(wait, &a, 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	release()
	s := writers.snapshot()
	if len(writers.active) != 0 || s.Waiting != 0 || s.Queued != 2 || s.Refused != 1 || s.QueueTimeouts != 1 || s.LastRefusal == nil {
		t.Fatalf("leak or wrong counters: %+v", s)
	}
}

func TestTelemetrySQLiteQueueCancellationAtHandoff(t *testing.T) {
	var writers sqliteWriters
	var pool sql.DB
	ctx := t.Context()
	for i := 0; i < 40; i++ {
		release, err := writers.acquire(ctx, &pool, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		child, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			next, err := writers.acquire(child, &pool, time.Minute)
			if err == nil {
				next()
			} else if !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		}()
		waitForQueued(t, &writers, 1)
		go func() { defer wg.Done(); cancel() }()
		release()
		wg.Wait()
	}
	s := writers.snapshot()
	if len(writers.active) != 0 || s.Queued != 40 || s.Waiting != 0 || s.Refused != 0 || s.LastRefusal != nil {
		t.Fatalf("leak after cancellation: %+v", s)
	}
}

func TestTelemetrySQLiteQueueBeforeConnectionAndCrossTable(t *testing.T) {
	g, err := openTestSQLite(t, "file:"+filepath.Join(t.TempDir(), "gate.db")+"?_pragma=busy_timeout(2)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.AutoMigrate(&model.MetricSample{}, &model.InstancePluginData{}); err != nil {
		t.Fatal(err)
	}
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(2)
	inside := make(chan struct{})
	finish := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(finish) }) }
	defer unlock()
	if err = g.Callback().Create().Before("gorm:create").Register("test:wait", func(tx *gorm.DB) {
		if tx.Statement.Table == "metric_samples" {
			close(inside)
			<-finish
		}
	}); err != nil {
		t.Fatal(err)
	}
	m := &MetricRepository{db: g}
	p := &PluginDataRepository{db: g.Session(&gorm.Session{NewDB: true})}
	first := make(chan error, 1)
	second := make(chan error, 1)
	before := TelemetryWriteStatus()
	ts := time.Now().UTC()
	go func() { first <- m.Insert(t.Context(), []*model.MetricSample{{Metric: "cpu", AgentID: 1, TS: ts}}) }()
	select {
	case <-inside:
	case err := <-first:
		t.Fatalf("first batch did not enter: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("first writer")
	}
	sample := &model.InstancePluginData{AgentID: 1, Plugin: "os_monitor", MetricName: "cpu", TS: ts}
	go func() { second <- p.Insert(t.Context(), []*model.InstancePluginData{sample}) }()
	waitForQueued(t, &telemetryWriters, 1)
	if st := pool.Stats(); st.InUse != 1 {
		t.Fatalf("using all connections %+v", st)
	}
	read, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	var n int
	if err := pool.QueryRowContext(read, "select count(*) from metric_samples").Scan(&n); err != nil || n != 0 {
		t.Fatalf("reader blocked or dirty read %v count=%d", err, n)
	}
	unlock()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	after := TelemetryWriteStatus()
	if after.Waiting != 0 || after.Queued != before.Queued+1 || after.Retries != before.Retries || after.Refused != before.Refused || sample.ID == 0 {
		t.Fatalf("want queue without database retries: %+v => %+v, id=%d", before, after, sample.ID)
	}
}

func TestTelemetrySQLiteExternalLockAndRetrySameBatch(t *testing.T) {
	g, err := openTestSQLite(t, "file:"+filepath.Join(t.TempDir(), "busy.db")+"?_pragma=busy_timeout(3)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.AutoMigrate(&model.MetricSample{}); err != nil {
		t.Fatal(err)
	}
	lock := g.Begin()
	if lock.Error != nil {
		t.Fatal(lock.Error)
	}
	defer lock.Rollback()
	before := TelemetryWriteStatus()
	m := &MetricRepository{db: g}
	ts := time.Now().UTC()
	batch := []*model.MetricSample{{Metric: "cpu", AgentID: 1, TS: ts, Value: 29}}
	err = m.Insert(t.Context(), batch)
	if !errors.Is(err, ErrTelemetryNotWritten) || !db.IsSQLiteBusy(err) || batch[0].ID != 0 {
		t.Fatalf("refusal %v row=%+v", err, batch[0])
	}
	after := TelemetryWriteStatus()
	if after.QueueTimeouts != before.QueueTimeouts || after.Refused != before.Refused+1 || after.Retries != before.Retries+2 || after.Recovered != before.Recovered ||
		after.LastRefusal == nil || after.Waiting != 0 {
		t.Fatalf("unexpected stats %+v -> %+v", before, after)
	}
	if err = lock.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err = m.Insert(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	var rows []model.MetricSample
	if err = g.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].TSUnix != ts.Unix() || rows[0].Value != 29 {
		t.Fatalf("retry err=%v rows=%+v", err, rows)
	}
	// A client retransmission is not an internal retry.
	if TelemetryWriteStatus().Recovered != before.Recovered {
		t.Fatal("misattributed retry")
	}
}

// Simulate a driver that actually committed but returns an error to the caller.
// The application must not retry or tell an agent that this is safe to replay.
type lostCommitReply struct{ *sql.DB }

func (p lostCommitReply) GetDBConn() (*sql.DB, error) { return p.DB, nil }

func (p lostCommitReply) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &uncertainTelemetryCommit{tx}, nil
}

type uncertainTelemetryCommit struct{ *sql.Tx }

func (tx *uncertainTelemetryCommit) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	return errors.New("SQLITE_BUSY: lost commit reply")
}

func TestTelemetrySQLiteCommitFailureNeverAuthorizesReplay(t *testing.T) {
	g, _ := newMetricTestDB(t)
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	writer := g.Session(&gorm.Session{NewDB: true, Initialized: true})
	writer.Statement.ConnPool = lostCommitReply{pool}
	before := TelemetryWriteStatus()
	err = (&MetricRepository{db: writer}).Insert(t.Context(), []*model.MetricSample{{AgentID: 1, Metric: "cpu", Value: 9, TS: time.Now().UTC()}})
	if !db.IsSQLiteBusy(err) || errors.Is(err, ErrTelemetryNotWritten) {
		t.Fatalf("ambiguous write=%v", err)
	}
	var n int64
	if e := g.Model(&model.MetricSample{}).Count(&n).Error; e != nil || n != 1 {
		t.Fatalf("committed rows=%d err=%v", n, e)
	}
	if after := TelemetryWriteStatus(); after.Refused != before.Refused || after.Retries != before.Retries {
		t.Fatalf("uncertain write must not be marked as a known refusal: %+v -> %+v", before, after)
	}
}
