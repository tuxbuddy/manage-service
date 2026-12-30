package dao

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// ErrTelemetryNotWritten is only returned before starting a transaction or
// after a confirmed rollback. Never infer this from SQLITE_BUSY on COMMIT.
var ErrTelemetryNotWritten = errors.New("sqlite telemetry write not accepted")

// SQLiteWriteStatus counts write operations in this process. A plugin upload
// can write raw data and a derived metric batch separately. These counters
// cannot be used as the number of failed HTTP requests.
type SQLiteWriteStatus struct {
	Waiting       int        `json:"waiting"`
	Queued        uint64     `json:"queued_total"`
	Retries       uint64     `json:"retries_total"`
	Recovered     uint64     `json:"recovered_total"`
	QueueTimeouts uint64     `json:"queue_timeouts_total"`
	Refused       uint64     `json:"refused_total"`
	LastRefusal   *time.Time `json:"last_refusal,omitempty"`
}

// Keep the WAL readers and unrelated databases independent. Do not consume a
// SQL connection or copy the incoming rows while waiting behind another writer.
// Entries live only while an owner or a waiter references the pool.
type sqliteWriters struct {
	mu     sync.Mutex
	active map[*sql.DB]*sqliteWriter
	stats  SQLiteWriteStatus
}

type sqliteWriter struct {
	busy chan struct{}
	refs int
}

var telemetryWriters sqliteWriters

func TelemetryWriteStatus() SQLiteWriteStatus {
	return telemetryWriters.snapshot()
}

func (w *sqliteWriters) snapshot() SQLiteWriteStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
}

func (w *sqliteWriters) acquire(ctx context.Context, pool *sql.DB, limit time.Duration) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	lane := w.active[pool]
	if lane == nil {
		lane = &sqliteWriter{busy: make(chan struct{}, 1)}
		if w.active == nil {
			w.active = make(map[*sql.DB]*sqliteWriter)
		}
		w.active[pool] = lane
	}
	lane.refs++
	drop := func() {
		lane.refs--
		if lane.refs == 0 {
			delete(w.active, pool)
		}
	}
	release := func() {
		w.mu.Lock()
		<-lane.busy
		drop()
		w.mu.Unlock()
	}
	select {
	case lane.busy <- struct{}{}:
		w.mu.Unlock()
		return release, nil
	default:
		w.stats.Queued++
		w.stats.Waiting++
		w.mu.Unlock()
	}

	timer := time.NewTimer(limit)
	defer timer.Stop()
	var acquired bool
	select {
	case lane.busy <- struct{}{}:
		acquired = true
	case <-ctx.Done():
	case <-timer.C:
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.stats.Waiting--
	if acquired {
		// Cancellation and ownership can both become ready in one select.
		if ctx.Err() == nil {
			return release, nil
		}
		<-lane.busy
	}
	drop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.stats.QueueTimeouts++
	w.refusedLocked()
	return nil, ErrTelemetryNotWritten
}

func (w *sqliteWriters) refusedLocked() {
	at := time.Now().UTC()
	w.stats.Refused++
	w.stats.LastRefusal = &at
}

func (w *sqliteWriters) refused(err error) error {
	w.mu.Lock()
	w.refusedLocked()
	w.mu.Unlock()
	return errors.Join(ErrTelemetryNotWritten, err)
}

func (w *sqliteWriters) retry() {
	w.mu.Lock()
	w.stats.Retries++
	w.mu.Unlock()
}

func (w *sqliteWriters) recovered() {
	w.mu.Lock()
	w.stats.Recovered++
	w.mu.Unlock()
}
