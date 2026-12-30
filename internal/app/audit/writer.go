package audit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// WriteStatus covers this process only, across projects. Totals count logical
// records, except WriteErrorsTotal which counts failed write attempts.
// Submitted = Confirmed + Pending + HTTPDropped + Unconfirmed.
// Deferred = Recovered + RetryPending + Unconfirmed.
type WriteStatus struct {
	SubmittedTotal     uint64     `json:"submitted_total"`
	ConfirmedTotal     uint64     `json:"confirmed_total"`
	Pending            uint64     `json:"pending"`
	QueueDepth         int        `json:"queue_depth"`
	QueueCapacity      int        `json:"queue_capacity"`
	HTTPDroppedTotal   uint64     `json:"http_dropped_total"`
	WriteErrorsTotal   uint64     `json:"write_errors_total"`
	DeferredTotal      uint64     `json:"deferred_total"`
	RetryPending       uint64     `json:"retry_pending"`
	RecoveredTotal     uint64     `json:"recovered_total"`
	UnconfirmedTotal   uint64     `json:"unconfirmed_total"`
	RetryOverflowTotal uint64     `json:"retry_overflow_total"`
	LastErrorKind      string     `json:"last_error_kind,omitempty"`
	LastErrorAt        *time.Time `json:"last_error_at,omitempty"`
	LastUnconfirmedAt  *time.Time `json:"last_unconfirmed_at,omitempty"`
	LastDropAt         *time.Time `json:"last_drop_at,omitempty"`
}

const (
	writeBudget = 5 * time.Second
	batchFlush  = 100 * time.Millisecond
)

var errInsertPanic = errors.New("audit insert panic")

var writes = newWriter(8192, 256, []time.Duration{250 * time.Millisecond, time.Second, 5 * time.Second})

// WriteSnapshot is for replica metrics and super-admin telemetry.
func WriteSnapshot() WriteStatus { return writes.snapshot() }

// Drain waits for accepted work, including delayed retries, before closing SQL.
func Drain(ctx context.Context) error { return writes.drain(ctx) }

type queuedAudit struct {
	repo *dao.AuditRepository
	row  model.AuditLog
}

type writeBatch struct {
	repo    *dao.AuditRepository
	rows    []model.AuditLog
	attempt int
	isolate bool
}

type writer struct {
	httpOnce, retryOnce sync.Once
	http                chan queuedAudit
	retries             chan writeBatch
	delays              []time.Duration
	insert              func(*dao.AuditRepository, context.Context, []model.AuditLog) error

	mu       sync.Mutex
	status   WriteStatus
	reserved int // includes timers, queued and running retry batches
	idle     chan struct{}
}

func newWriter(depth, retries int, delays []time.Duration) *writer {
	return &writer{http: make(chan queuedAudit, depth), retries: make(chan writeBatch, retries), delays: delays, insert: (*dao.AuditRepository).InsertOnce}
}

func (w *writer) snapshot() WriteStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	view := w.status
	view.QueueDepth = len(w.http)
	view.QueueCapacity = cap(w.http)
	return view
}

func (w *writer) drain(ctx context.Context) error {
	w.mu.Lock()
	if w.status.Pending == 0 {
		w.mu.Unlock()
		return nil
	}
	if w.idle == nil {
		w.idle = make(chan struct{})
	}
	idle := w.idle
	w.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("audit drain with %d pending records: %w", w.snapshot().Pending, ctx.Err())
	}
}

func (w *writer) finishLocked(n uint64) {
	w.status.Pending -= n
	if w.status.Pending == 0 && w.idle != nil {
		close(w.idle)
		w.idle = nil
	}
}

// The HTTP path never waits for storage, a retry slot or a backoff.
func (w *writer) enqueue(q queuedAudit) {
	w.httpOnce.Do(func() {
		for range 2 {
			async.GoSafeLabeled("audit-writer", func() {
				for first := range w.http {
					w.flush(first)
				}
			})
		}
	})
	w.mu.Lock()
	w.status.SubmittedTotal++
	select {
	case w.http <- q:
		w.status.Pending++
		w.mu.Unlock()
	default:
		now := time.Now().UTC()
		w.status.LastDropAt = &now
		w.status.HTTPDroppedTotal++
		n := w.status.HTTPDroppedTotal
		w.mu.Unlock()
		if n%1024 == 1 {
			logx.Warn("audit queue overflow", "dropped_total", n)
		}
	}
}

// Keep the originating repository with each request, even if another HTTP
// server is installed while a batch is waiting.
func (w *writer) flush(first queuedAudit) {
	batch := make([]model.AuditLog, 0, dao.AuditBatchSize)
	batch = append(batch, first.row)
	repo := first.repo
	timer := time.NewTimer(batchFlush)
	defer timer.Stop()
collect:
	for len(batch) < dao.AuditBatchSize {
		select {
		case next, ok := <-w.http:
			if !ok {
				break collect
			}
			if next.repo != repo {
				w.run(context.Background(), writeBatch{repo: repo, rows: batch})
				batch = make([]model.AuditLog, 0, dao.AuditBatchSize)
				repo = next.repo
			}
			batch = append(batch, next.row)
		case <-timer.C:
			break collect
		}
	}
	w.run(context.Background(), writeBatch{repo: repo, rows: batch})
}

func (w *writer) record(ctx context.Context, repo *dao.AuditRepository, rows []model.AuditLog) {
	w.mu.Lock()
	w.status.SubmittedTotal += uint64(len(rows))
	w.status.Pending += uint64(len(rows))
	w.mu.Unlock()
	w.run(ctx, writeBatch{repo: repo, rows: rows})
}

// One slot is held for the entire retry lifetime. Each timer has a reserved
// place in retries, so slow SQL cannot lead to unbounded waiting goroutines.
func (w *writer) schedule(b writeBatch) {
	w.retryOnce.Do(func() {
		for range 2 {
			async.GoSafeLabeled("audit-retry", func() {
				for next := range w.retries {
					w.run(context.Background(), next)
				}
			})
		}
	})
	delay := w.delays[b.attempt]
	b.attempt++
	time.AfterFunc(delay, func() { w.retries <- b })
}

func (w *writer) attempt(ctx context.Context, b writeBatch) (err error) {
	// A driver panic must not take a worker down with its in-flight batch.
	defer func() {
		if recover() != nil {
			err = errInsertPanic
		}
	}()
	return w.insert(b.repo, ctx, b.rows)
}

func (w *writer) run(parent context.Context, b writeBatch) {
	ctx, cancel := context.WithTimeout(parent, writeBudget)
	defer cancel()
	if b.isolate && b.attempt == len(w.delays) && len(b.rows) > 1 {
		// Only on the last retry of a constraint/data error. Share one deadline
		// for the batch so one invalid row cannot extend retries for its peers.
		for i := range b.rows {
			single := b
			single.rows = b.rows[i : i+1]
			w.complete(single, w.attempt(ctx, single), i == len(b.rows)-1)
		}
		return
	}
	w.complete(b, w.attempt(ctx, b), true)
}

func failureKind(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errInsertPanic):
		return "internal"
	case dao.AuditRowError(err):
		return "data"
	default:
		return "database"
	}
}

func (w *writer) complete(b writeBatch, err error, last bool) {
	n := uint64(len(b.rows))
	w.mu.Lock()
	st := &w.status
	if err == nil {
		st.ConfirmedTotal += n
		if b.attempt > 0 {
			st.RetryPending -= n
			st.RecoveredTotal += n
			if last {
				w.reserved--
			}
		}
		w.finishLocked(n)
		w.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	st.LastErrorAt = &now
	st.WriteErrorsTotal++
	kind := failureKind(err)
	st.LastErrorKind = kind
	if st.WriteErrorsTotal%1024 == 1 {
		defer logx.Warn("audit write failed", "kind", kind, "failed_attempts_total", st.WriteErrorsTotal)
	}
	if b.attempt == 0 {
		st.DeferredTotal += n
		st.RetryPending += n
	}
	if b.attempt < len(w.delays) && (b.attempt > 0 || w.reserved < cap(w.retries)) {
		if b.attempt == 0 {
			w.reserved++
		}
		w.mu.Unlock()
		b.isolate = kind == "data"
		w.schedule(b)
		return
	}
	if b.attempt == 0 {
		st.RetryOverflowTotal += n
	} else if last {
		w.reserved--
	}
	st.RetryPending -= n
	st.UnconfirmedTotal += n
	st.LastUnconfirmedAt = &now
	total := st.UnconfirmedTotal
	w.finishLocked(n)
	w.mu.Unlock()
	if (total-n)/1024 < total/1024 || total == n {
		logx.Warn("audit records unconfirmed", "unconfirmed_total", total)
	}
}
