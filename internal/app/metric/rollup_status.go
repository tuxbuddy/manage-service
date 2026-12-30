package metric

import (
	"context"
	"slices"
	"sync"
	"time"
)

// RollupWorkerStatus is a per-process observation. It does not certify a
// cluster-wide owner or the freshness of every historical bucket.
type RollupWorkerStatus struct {
	Mode        string         `json:"mode"` // starting, lease, per_replica, clickhouse or stopped
	Active      bool           `json:"active"`
	Running     bool           `json:"running"`
	Completed   uint64         `json:"completed_total"`
	Failed      uint64         `json:"failed_total"`
	Interrupted uint64         `json:"interrupted_total"`
	Last        *RollupAttempt `json:"last,omitempty"`
}

// RollupAttempt only reports fixed stage names. SQL and error text stay
// out of the dashboard and the heartbeat.
type RollupAttempt struct {
	EndedAt      time.Time `json:"ended_at"`
	DurationMS   int64     `json:"duration_ms"`
	Outcome      string    `json:"outcome"`
	FailedStages []string  `json:"failed_stages,omitempty"`
}

type rollupMonitor struct {
	mu       sync.Mutex
	snapshot RollupWorkerStatus
}

var rollupStats rollupMonitor

func RollupWorkerSnapshot() RollupWorkerStatus { return rollupStats.read() }

func (m *rollupMonitor) read() RollupWorkerStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.snapshot
	if out.Mode == "" {
		out.Mode = "starting"
	}
	if out.Last != nil {
		record := *out.Last
		record.FailedStages = slices.Clone(record.FailedStages)
		out.Last = &record
	}
	return out
}

func (m *rollupMonitor) setMode(mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshot.Mode = mode
	m.snapshot.Active = false
	m.snapshot.Running = false
}

func (m *rollupMonitor) active(value bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshot.Active = value
}

func (m *rollupMonitor) observe(ctx context.Context, run func() []string) {
	started := time.Now()
	m.mu.Lock()
	m.snapshot.Running = true
	m.mu.Unlock()
	completed := false
	var failures []string
	defer func() {
		end := time.Now()
		attempt := &RollupAttempt{EndedAt: end.UTC(), DurationMS: end.Sub(started).Milliseconds(), FailedStages: slices.Clone(failures)}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.snapshot.Running = false
		switch {
		case !completed || ctx.Err() != nil:
			m.snapshot.Interrupted++
			attempt.Outcome = "interrupted"
		case len(failures) > 0:
			m.snapshot.Failed++
			attempt.Outcome = "failed"
		default:
			m.snapshot.Completed++
			attempt.Outcome = "completed"
		}
		m.snapshot.Last = attempt
	}()
	failures = run()
	completed = true
}
