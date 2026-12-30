package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"gorm.io/gorm"
)

func isolatedWriter(t *testing.T, capacity int, backoff ...time.Duration) *writer {
	t.Helper()
	w := newWriter(64, capacity, backoff)
	t.Cleanup(func() {
		if idle(t, w) {
			close(w.http)
			close(w.retries)
		}
	})
	return w
}

func balanced(s WriteStatus) bool {
	return s.SubmittedTotal == s.Pending+s.HTTPDroppedTotal+s.ConfirmedTotal+s.UnconfirmedTotal &&
		s.DeferredTotal == s.RetryPending+s.RecoveredTotal+s.UnconfirmedTotal &&
		s.RetryPending <= s.Pending && s.RetryOverflowTotal <= s.UnconfirmedTotal &&
		s.RecoveredTotal <= s.ConfirmedTotal && s.QueueDepth <= s.QueueCapacity && uint64(s.QueueDepth) <= s.Pending
}

func idle(t *testing.T, w *writer) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := w.drain(ctx); err != nil {
		t.Error(err)
		return false
	}
	st := w.snapshot()
	if !balanced(st) || st.Pending != 0 || st.RetryPending != 0 || st.QueueDepth != 0 ||
		w.reserved != 0 {
		t.Errorf("audit accounting at rest: %+v", st)
		return false
	}
	return true
}

func TestAuditCommitAcknowledgementLost(t *testing.T) {
	svc := auditDB(t)
	w := isolatedWriter(t, 8, time.Millisecond, 10*time.Millisecond)
	var attempts atomic.Int32
	if err := db.GetDB().Callback().Create().After("gorm:commit_or_rollback_transaction").Register(
		"test:lose-ack", func(tx *gorm.DB) {
			if tx.Error == nil && tx.Statement.Table == "audit_logs" && attempts.Add(1) == 1 {
				_ = tx.AddError(errors.New("lost ack after commit"))
			}
		}); err != nil {
		t.Fatal(err)
	}
	row := *svc.buildLog(t.Context(), Entry{Username: "reviewer", UserID: 7, Path: "/duty", RequestID: "shared"})
	other := *svc.buildLog(t.Context(), Entry{Username: "reviewer", UserID: 7, Path: "/duty", RequestID: "shared"})
	source := []model.AuditLog{row, other}
	w.record(t.Context(), svc.repo, source)
	idle(t, w)
	st := w.snapshot()
	if attempts.Load() != 2 || st.WriteErrorsTotal != 1 || st.ConfirmedTotal != 2 || st.RecoveredTotal != 2 ||
		st.LastErrorKind != "database" || st.UnconfirmedTotal != 0 || st.LastErrorAt == nil || st.LastUnconfirmedAt != nil {
		t.Fatalf("ack loss: %+v", st)
	}
	if source[0].ID != 0 || source[1].ID != 0 {
		t.Fatal("insert mutated retry rows")
	}
	rows := persisted(t, 2)
	if rows[0].WriteKey == nil || rows[1].WriteKey == nil || *rows[0].WriteKey == *rows[1].WriteKey || !row.CreatedAt.Equal(rows[0].CreatedAt) {
		t.Fatal("distinct logical writes or original timestamp lost")
	}
	body, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(body), "write_key") || strings.Contains(string(body), *row.WriteKey) {
		t.Fatal("internal key in audit JSON")
	}
	// Replaying an old row alongside a fresh one does not revise history, even
	// if the driver has assigned an ID that now belongs to something else.
	oldID := rows[0].ID
	rows[0].Path = "/must-not-replace"
	third := *svc.buildLog(t.Context(), Entry{Path: "/new"})
	third.ID = oldID
	if err := svc.repo.InsertOnce(t.Context(), []model.AuditLog{rows[0], third}); err != nil {
		t.Fatal(err)
	}
	all := persisted(t, 3)
	if all[0].ID != oldID || all[0].Path != "/duty" || all[2].Path != "/new" {
		t.Fatal("existing audit mutated or new audit suppressed")
	}
}

func TestAuditIsolatesRejectedRow(t *testing.T) {
	svc := auditDB(t)
	w := isolatedWriter(t, 8, time.Millisecond, time.Millisecond)
	if err := db.GetDB().Exec("CREATE TRIGGER bad_row BEFORE INSERT ON audit_logs WHEN NEW.path = '/reject' BEGIN SELECT RAISE(ABORT,'invalid data'); END").Error; err != nil {
		t.Fatal(err)
	}
	var rows []model.AuditLog
	for _, path := range []string{"/keep-1", "/reject", "/keep-2"} {
		rows = append(rows, *svc.buildLog(t.Context(), Entry{Path: path}))
	}
	w.record(t.Context(), svc.repo, rows)
	idle(t, w)
	st := w.snapshot()
	if st.LastErrorKind != "data" || st.SubmittedTotal != 3 || st.RecoveredTotal != 2 || st.UnconfirmedTotal != 1 || st.WriteErrorsTotal != 3 ||
		st.LastUnconfirmedAt == nil || st.RetryOverflowTotal != 0 {
		t.Fatalf("isolation: %+v", st)
	}
	kept := persisted(t, 2)
	if kept[0].Path != "/keep-1" || kept[1].Path != "/keep-2" {
		t.Fatal("incorrect peers persisted")
	}
}

func TestAuditLegacyNULLKeys(t *testing.T) {
	svc := auditDB(t)
	sql := db.GetDB()
	if err := sql.Migrator().DropTable(&model.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"CREATE TABLE audit_logs (id INTEGER PRIMARY KEY AUTOINCREMENT, path text, action varchar(16) NOT NULL)", "INSERT INTO audit_logs(path,action) VALUES ('/one','write'), ('/two','write')"} {
		if err := sql.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := sql.AutoMigrate(&model.AuditLog{}); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate an old writer after rolling back the application.
	if err := sql.Exec("INSERT INTO audit_logs(path,action) VALUES ('/old','write')").Error; err != nil {
		t.Fatal(err)
	}
	svc.Record(t.Context(), Entry{Path: "/new"})
	rows := persisted(t, 4)
	if rows[0].WriteKey != nil || rows[1].WriteKey != nil || rows[2].WriteKey != nil || rows[3].WriteKey == nil || rows[3].Path != "/new" {
		t.Fatal("legacy compatibility")
	}
	if err := sql.Exec("INSERT INTO audit_logs(path,action,write_key) VALUES ('/duplicate','write',?)", *rows[3].WriteKey).Error; err == nil {
		t.Fatal("key not unique")
	}
}

func TestAuditRetryCapacityAndExhaustion(t *testing.T) {
	w := isolatedWriter(t, 1, time.Millisecond, time.Millisecond, time.Millisecond)
	blocked := make(chan struct{})
	started := make(chan struct{})
	var calls atomic.Int32
	w.insert = func(_ *dao.AuditRepository, ctx context.Context, _ []model.AuditLog) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("write has no deadline")
		}
		if calls.Add(1) == 2 {
			close(started)
			select {
			case <-blocked:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return errors.New("storage unavailable")
	}
	w.record(t.Context(), nil, make([]model.AuditLog, 5))
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("no retry")
	}
	// A running retry still consumes its slot. A new initial failure never waits.
	w.record(t.Context(), nil, make([]model.AuditLog, 2))
	st := w.snapshot()
	if !balanced(st) || st.RetryOverflowTotal != 2 || st.RetryPending != 5 || st.UnconfirmedTotal != 2 || st.HTTPDroppedTotal != 0 {
		t.Errorf("overflow: %+v", st)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(w.drain(canceled), context.Canceled) {
		t.Error("drain ignored its deadline")
	}
	close(blocked)
	idle(t, w)
	st = w.snapshot()
	if calls.Load() != 5 || st.WriteErrorsTotal != 5 || st.DeferredTotal != 7 || st.UnconfirmedTotal != 7 || st.RetryOverflowTotal != 2 || st.LastUnconfirmedAt == nil || st.LastDropAt != nil {
		t.Fatalf("exhaustion: %+v", st)
	}
}

func TestAuditSanitizedFailureKind(t *testing.T) {
	if failureKind(fmt.Errorf("wrapped: %w", context.Canceled)) != "canceled" || failureKind(context.DeadlineExceeded) != "timeout" || failureKind(errors.New("sensitive query")) != "database" {
		t.Fatal("incorrect failure category")
	}
}

func TestAuditWorkerPanicAndCanceledRequest(t *testing.T) {
	w := isolatedWriter(t, 2, time.Millisecond, time.Millisecond)
	var calls atomic.Int32
	w.insert = func(_ *dao.AuditRepository, ctx context.Context, _ []model.AuditLog) error {
		switch calls.Add(1) {
		case 1:
			panic("interrupted insert")
		case 2:
			if ctx.Err() != nil {
				t.Error("retry inherited cancellation")
			}
			return nil
		default:
			return fmt.Errorf("unexpected extra attempt")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w.record(ctx, nil, make([]model.AuditLog, 1))
	idle(t, w)
	if st := w.snapshot(); st.LastErrorKind != "internal" || st.RecoveredTotal != 1 || st.WriteErrorsTotal != 1 || st.ConfirmedTotal != 1 {
		t.Fatalf("recovered: %+v", st)
	}
}

func TestAuditQueueOverflowAndRepositoryAffinity(t *testing.T) {
	w := isolatedWriter(t, 32, time.Millisecond, time.Millisecond)
	// Start two consumers, pin both in the store and fill the channel without
	// relying on scheduling or a slow real database.
	blocked := make(chan struct{})
	ready := make(chan struct{}, 2)
	var count atomic.Int32
	repos := []*dao.AuditRepository{{}, {}}
	w.insert = func(r *dao.AuditRepository, ctx context.Context, rows []model.AuditLog) error {
		if len(rows) > dao.AuditBatchSize {
			t.Errorf("oversize batch %d", len(rows))
		}
		for _, row := range rows {
			if r != repos[row.UserID] {
				t.Error("wrong repository")
			}
		}
		if count.Add(1) <= 2 {
			ready <- struct{}{}
			select {
			case <-blocked:
			case <-ctx.Done():
				t.Error("test stall exceeded budget")
			}
		}
		return nil
	}
	entry := func(i int) queuedAudit {
		return queuedAudit{repo: repos[i%2], row: model.AuditLog{UserID: uint64(i % 2)}}
	}
	for range 2 {
		w.enqueue(entry(0))
		select {
		case <-ready:
		case <-time.After(15 * time.Second):
			t.Fatal("worker did not start")
		}
	}
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for j := range 32 {
				w.enqueue(entry(i + j))
				if !balanced(w.snapshot()) {
					t.Error("inconsistent snapshot")
				}
			}
		})
	}
	wg.Wait()
	st := w.snapshot()
	close(blocked)
	if st.HTTPDroppedTotal != 64 || st.Pending != 66 || st.QueueDepth != 64 || st.LastDropAt == nil || st.UnconfirmedTotal != 0 {
		t.Errorf("queue: %+v", st)
	}
	idle(t, w)
	if st = w.snapshot(); st.ConfirmedTotal != 66 || st.DeferredTotal != 0 || st.SubmittedTotal != 130 {
		t.Fatalf("queue drain: %+v", st)
	}
}
