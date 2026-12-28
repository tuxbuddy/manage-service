package ingestguard

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"time"
)

// These are shared process limits across both authenticated Agent listeners.
// They restrict the number of handlers that can contend for SQL connections.
// They do not reserve actual database connections or hold any while waiting.
const queueBudget = 2 * time.Second

type TrafficClass int

const (
	Upload TrafficClass = iota
	Heartbeat
	TaskPull
	trafficClasses
)

type TrafficLane struct {
	Limit       int        `json:"limit"`
	QueueLimit  int        `json:"queue_limit"`
	Active      int        `json:"active"`
	Waiting     int        `json:"waiting"`
	Queued      uint64     `json:"queued_total"`
	Resumed     uint64     `json:"resumed_total"`
	TimedOut    uint64     `json:"timeouts_total"`
	Full        uint64     `json:"full_total"`
	Canceled    uint64     `json:"canceled_total"`
	LastRefusal *time.Time `json:"last_refusal,omitempty"`
}

type TrafficStatus struct {
	OpenLimit   int         `json:"open_limit"`
	InUse       int         `json:"in_use"`
	Open        int         `json:"open"`
	Waits       int64       `json:"pool_waits_total"`
	WaitMillis  int64       `json:"pool_wait_ms_total"`
	QueueMillis int64       `json:"queue_timeout_ms"`
	Upload      TrafficLane `json:"upload"`
	Heartbeat   TrafficLane `json:"heartbeat"`
	Pull        TrafficLane `json:"task_pull"`
}

type lane struct {
	mu     sync.Mutex
	active chan struct{}
	state  TrafficLane
}

type Traffic struct {
	stats func() sql.DBStats
	wait  time.Duration
	lanes [trafficClasses]lane
}

var sharedTraffic atomic.Pointer[Traffic]

// Disable this policy on SQLite, which has a dedicated WAL writer queue.
// For small external pools protect one slot from these three routes together
// whenever possible. A pool of fewer than four has no such guarantee.
func ConfigureTraffic(pool *sql.DB, driver string) {
	var limits *Traffic
	if pool != nil && (driver == "postgres" || driver == "mysql") {
		limits = newTraffic(pool.Stats, queueBudget)
	}
	sharedTraffic.Store(limits)
}

func newTraffic(stats func() sql.DBStats, wait time.Duration) *Traffic {
	n := min(512, stats().MaxOpenConnections)
	if n <= 0 {
		return nil
	}
	t := &Traffic{stats: stats, wait: wait}
	// E.g. with 20 connections allow 10 bulk uploads, 4 heartbeats and
	// 4 task pulls. Other paths (including audits) also share the pool.
	control := max(1, n/5)
	upload := max(1, min(n/2, n-2*control-1))
	for i, size := range []int{upload, control, control} {
		t.lanes[i].active = make(chan struct{}, size)
		t.lanes[i].state = TrafficLane{Limit: size, QueueLimit: 8 * size}
	}
	return t
}

func CurrentTraffic() *Traffic { return sharedTraffic.Load() }

func (l *lane) status() TrafficLane {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := l.state
	v.Active = len(l.active)
	return v
}

func (t *Traffic) Snapshot() *TrafficStatus {
	if t == nil {
		return nil
	}
	pool := t.stats()
	return &TrafficStatus{OpenLimit: pool.MaxOpenConnections, Open: pool.OpenConnections, InUse: pool.InUse, Waits: pool.WaitCount, WaitMillis: pool.WaitDuration.Milliseconds(),
		QueueMillis: t.wait.Milliseconds(), Upload: t.lanes[Upload].status(), Heartbeat: t.lanes[Heartbeat].status(), Pull: t.lanes[TaskPull].status()}
}

func (l *lane) refuse(timeout bool) {
	if timeout {
		l.state.TimedOut++
	} else {
		l.state.Full++
	}
	now := time.Now().UTC()
	l.state.LastRefusal = &now
}

// Enter admits one handler or returns false before dispatch. The caller
// defers the returned release for the whole handler, including panics.
func (t *Traffic) Enter(ctx context.Context, class TrafficClass) (func(), bool) {
	if t == nil {
		return func() {}, true
	}
	l := &t.lanes[class]
	if ctx.Err() != nil {
		return nil, false
	}
	select {
	case l.active <- struct{}{}:
		return l.leave, true
	default:
	}
	l.mu.Lock()
	if l.state.Waiting >= l.state.QueueLimit {
		l.refuse(false)
		l.mu.Unlock()
		return nil, false
	}
	l.state.Queued++
	l.state.Waiting++
	l.mu.Unlock()

	timer := time.NewTimer(t.wait)
	defer timer.Stop()
	acquired := false
	select {
	case l.active <- struct{}{}:
		acquired = true
	case <-timer.C:
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state.Waiting--
	switch {
	case ctx.Err() != nil:
		l.state.Canceled++
		if acquired {
			l.leave()
		}
		return nil, false
	case !acquired:
		l.refuse(true)
		return nil, false
	default:
		l.state.Resumed++
		return l.leave, true
	}
}

func (l *lane) leave() { <-l.active }
