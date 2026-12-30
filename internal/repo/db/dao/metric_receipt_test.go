package dao

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func receiptRows(id uint64, n int) ([]*model.MetricSample, [][sha256.Size]byte) {
	rows := make([]*model.MetricSample, n)
	marks := make([][sha256.Size]byte, n)
	hash := sha256.New()
	for i := range rows {
		rows[i] = &model.MetricSample{AgentID: id, TS: time.Unix(1700000000+int64(i), 0).UTC(), Metric: "cpu_usage", Value: float64(i)}
		_, _ = fmt.Fprintln(hash, i) // hash.Hash.Write never returns an error.
		hash.Sum(marks[i][:0])
	}
	return rows, marks
}

func TestHostReceiptBoundaries(t *testing.T) {
	when := time.Unix(1700000000, 0)
	_, marks := receiptRows(1, HostReceiptLimit+2)
	raw := "[]"
	for i := 1; i <= HostReceiptLimit+1; i++ {
		skipped, next, _, err := matchHostReceipt(raw, marks[:i], when)
		if err != nil || skipped != i-1 {
			t.Fatalf("prefix %d skip=%d err=%v", i, skipped, err)
		}
		raw = next
	}
	var history []hostReceipt
	if err := json.Unmarshal([]byte(raw), &history); err != nil || len(history) != HostReceiptLimit {
		t.Fatalf("bounded receipt length=%d err=%v", len(history), err)
	}
	if skip, _, _, _ := matchHostReceipt(raw, marks[:1], when); skip != 0 {
		t.Fatal("oldest receipt was not evicted")
	}
	if skip, same, _, err := matchHostReceipt(raw, marks[:2], when.Add(23*time.Hour)); skip != 2 || raw != same || err != nil {
		t.Fatal("duplicate changed receipt lifetime")
	}
	if skip, _, _, err := matchHostReceipt(raw, marks, when.Add(HostReceiptLifetime)); skip != 0 || err != nil {
		t.Fatal("expired receipts reused")
	}
	for _, bad := range []string{`{}`, `[{"count":-1}]`, `[{"count":0}]`, `xxx`} {
		if _, _, _, err := matchHostReceipt(bad, marks, when); err == nil {
			t.Fatal("read corrupt state", bad)
		}
	}
}

func TestHostReceiptConcurrentReplicas(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "shared.db") + "?_pragma=busy_timeout(3000)&_pragma=journal_mode(WAL)"
	var repos []*MetricRepository
	for i := 0; i < 3; i++ {
		g, err := openTestSQLite(t, dsn)
		if err != nil {
			t.Fatal(err)
		}
		if err = g.AutoMigrate(&model.MetricUploadReplayPage{}, &model.MetricUploadReceipt{}, &model.MetricSample{}); err != nil {
			t.Fatal(err)
		}
		repos = append(repos, &MetricRepository{db: g})
	}
	const n = 501
	data, marks := receiptRows(9, n)
	var wg sync.WaitGroup
	begin := make(chan struct{})
	results := make(chan int, 12)
	for i := 0; i < cap(results); i++ {
		repo := repos[i%len(repos)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			skip, err := repo.InsertHostBatch(t.Context(), data, marks, nil)
			if err != nil {
				t.Error(err)
				return
			}
			results <- skip.Duplicates
		}()
	}
	close(begin)
	wg.Wait()
	close(results)
	total := 0
	for skip := range results {
		if skip != 0 && skip != n {
			t.Fatal("partial duplicate", skip)
		}
		total += skip
	}
	var count int64
	if err := repos[0].db.Model(&model.MetricSample{}).Count(&count).Error; err != nil || total != 11*n || count != n {
		t.Fatalf("skip=%d rows=%d err=%v", total, count, err)
	}
	other, otherMarks := receiptRows(10, n)
	if skip, err := repos[1].InsertHostBatch(t.Context(), other, otherMarks, nil); skip.Duplicates != 0 || err != nil {
		t.Fatalf("agent crossed %+v err=%v", skip, err)
	}
	other[0].AgentID = 9
	if _, err := repos[1].InsertHostBatch(t.Context(), other, otherMarks, nil); !errors.Is(err, gorm.ErrInvalidData) {
		t.Fatalf("mixed identities: %v", err)
	}
}

func TestHostReceiptAndAllMetricChunksRollbackTogether(t *testing.T) {
	g, repo := newMetricTestDB(t)
	if err := g.AutoMigrate(&model.MetricUploadReplayPage{}, &model.MetricUploadReceipt{}); err != nil {
		t.Fatal(err)
	}
	rows, marks := receiptRows(1, 501)
	if err := g.Exec("CREATE TRIGGER stop_tail BEFORE INSERT ON metric_samples WHEN NEW.value=500 BEGIN SELECT RAISE(ABORT,'tail'); END").Error; err != nil {
		t.Fatal(err)
	}
	if skip, err := repo.InsertHostBatch(t.Context(), rows, marks, nil); err == nil || skip != (HostBatchResult{}) || errors.Is(err, ErrTelemetryNotWritten) {
		t.Fatalf("tail error skip=%+v err=%v", skip, err)
	}
	for _, table := range []any{&model.MetricUploadReplayPage{}, &model.MetricUploadReceipt{}, &model.MetricSample{}} {
		var n int64
		if err := g.Model(table).Count(&n).Error; err != nil || n != 0 {
			t.Fatalf("leaked %T=%d %v", table, n, err)
		}
	}
	if err := g.Exec("DROP TRIGGER stop_tail").Error; err != nil {
		t.Fatal(err)
	}
	if skip, err := repo.InsertHostBatch(t.Context(), rows, marks, nil); err != nil || skip.Duplicates != 0 {
		t.Fatalf("saved rolled back batch %+v err=%v", skip, err)
	}
	if rows[0].ID != 0 {
		t.Fatal("input modified")
	}
}

func TestHostReceiptSurvivesUnknownCommitResult(t *testing.T) {
	g, repo := newMetricTestDB(t)
	if err := g.AutoMigrate(&model.MetricUploadReplayPage{}, &model.MetricUploadReceipt{}); err != nil {
		t.Fatal(err)
	}
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	writer := g.Session(&gorm.Session{NewDB: true, Initialized: true})
	writer.Statement.ConnPool = lostCommitReply{pool}
	first := &MetricRepository{db: writer}
	rows, marks := receiptRows(1, 502)
	_, err = first.InsertHostBatch(t.Context(), rows[:501], marks[:501], nil)
	if !db.IsSQLiteBusy(err) || errors.Is(err, ErrTelemetryNotWritten) {
		t.Fatalf("lost reply marked safe: %v", err)
	}
	skip, err := repo.InsertHostBatch(t.Context(), rows, marks, nil)
	if err != nil || skip.Duplicates != 501 {
		t.Fatalf("skip=%+v err=%v", skip, err)
	}
	var n int64
	if err = g.Model(&model.MetricSample{}).Count(&n).Error; err != nil || n != 502 {
		t.Fatalf("rows=%d err=%v", n, err)
	}
}

func TestHostReceiptExternalStoreIsNeverRetriedOnAmbiguity(t *testing.T) {
	g, repo := newMetricTestDB(t)
	if err := g.AutoMigrate(&model.MetricUploadReplayPage{}, &model.MetricUploadReceipt{}); err != nil {
		t.Fatal(err)
	}
	rows, marks := receiptRows(1, 3)
	attempts := 0
	external := func(ctx context.Context, data []*model.MetricSample) error {
		attempts++
		return errors.New("SQLITE_BUSY: external outcome unknown")
	}
	if _, err := repo.InsertHostBatch(t.Context(), rows, marks, external); err == nil || errors.Is(err, ErrTelemetryNotWritten) || attempts != 1 {
		t.Fatalf("unsafe retry: attempts=%d err=%v", attempts, err)
	}
	var n int64
	if err := g.Model(&model.MetricUploadReceipt{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("unconfirmed receipt rows=%d err=%v", n, err)
	}
	if err := g.Transaction(func(tx *gorm.DB) error {
		_, err := (&MetricRepository{db: tx}).InsertHostBatch(t.Context(), rows, marks, external)
		return err
	}); err == nil || attempts != 1 {
		t.Fatalf("nested write %d err=%v", attempts, err)
	}
}
