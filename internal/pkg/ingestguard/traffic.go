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

// TrafficTiming contains process-local counters. Each queue departure
// contributes exactly one wait, including cancellations and timeouts.
// Handler time starts at admission and includes failures and panics.
type TrafficTiming struct {
	WaitFinished        uint64 `json:"wait_finished_total"`
	WaitSlow            uint64 `json:"wait_ge_500ms_total"`
	WaitMaxMillis       int64  `json:"wait_max_ms"`
	HandlerFinished     uint64 `json:"handler_finished_total"`
	HandlerSlow         uint64 `json:"handler_ge_500ms_total"`
	HandlerMaxMillis    int64  `json:"handler_max_ms"`
	ExpiredAcquisitions uint64 `json:"deadline_after_acquire_total"`
}

type TrafficLane struct {
	Timing      TrafficTiming `json:"timing"`
	Limit       int           `json:"limit"`
	QueueLimit  int           `json:"queue_limit"`
	Active      int           `json:"active"`
	Waiting     int           `json:"waiting"`
	Queued      uint64        `json:"queued_total"`
	Resumed     uint64        `json:"resumed_total"`
	TimedOut    uint64        `json:"timeouts_total"`
	Full        uint64        `json:"full_total"`
	Canceled    uint64        `json:"canceled_total"`
	LastRefusal *time.Time    `json:"last_refusal,omitempty"`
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
		return l.handler(), true
	default:
	}
	queued := time.Now()
	l.mu.Lock()
	if l.state.Waiting >= l.state.QueueLimit {
		l.refuse(false)
		l.mu.Unlock()
		return nil, false
	}
	l.state.Queued++
	l.state.Waiting++
	l.mu.Unlock()

	timer := time.NewTimer(t.wait - time.Since(queued))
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
	// A timer does not take precedence over a ready slot. A woken
	// goroutine may also spend time waiting for CPU or the accounting lock.
	// Recheck the monotonic budget at the point of admission.
	canceled := ctx.Err() != nil
	waited := time.Since(queued)
	timing := &l.state.Timing
	timing.WaitFinished++
	timing.WaitMaxMillis = max(timing.WaitMaxMillis, waited.Milliseconds())
	if waited >= 500*time.Millisecond {
		timing.WaitSlow++
	}
	if canceled || !acquired || waited >= t.wait {
		if canceled {
			l.state.Canceled++
		} else {
			l.refuse(true)
			if acquired {
				timing.ExpiredAcquisitions++
			}
		}
		if acquired {
			<-l.active
		}
		return nil, false
	}
	l.state.Resumed++
	return l.handler(), true
}

// The caller defers this callback exactly once. Capture the duration before
// taking the stats lock and free the slot before updating the counters.
func (l *lane) handler() func() {
	admitted := time.Now()
	return func() {
		elapsed := time.Since(admitted)
		<-l.active
		l.mu.Lock()
		timing := &l.state.Timing
		timing.HandlerFinished++
		timing.HandlerMaxMillis = max(timing.HandlerMaxMillis, elapsed.Milliseconds())
		if elapsed >= 500*time.Millisecond {
			timing.HandlerSlow++
		}
		l.mu.Unlock()
	}
}
