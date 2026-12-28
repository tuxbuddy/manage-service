package otelexport

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	collectorlogsv1 "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// OperationalStatus is local to this control-plane process. Do not include
// collector addresses, user-provided headers, errors, identities or samples.
type OperationalStatus struct {
	State        string     `json:"state"`
	Configured   bool       `json:"configured"`
	LastAccepted *time.Time `json:"last_accepted,omitempty"`
	LastFailure  *time.Time `json:"last_failure,omitempty"`
	FailureStage string     `json:"failure_stage,omitempty"`
	Stats        *Counters  `json:"stats,omitempty"`
}
type Counters struct {
	Metrics  uint64 `json:"metrics"`
	Logs     uint64 `json:"logs"`
	Failed   uint64 `json:"failed"`
	Dropped  uint64 `json:"dropped"`
	Unmapped uint64 `json:"unmapped"`
	Queued   int    `json:"queued"`
	Capacity int    `json:"capacity"`
}
type probe struct {
	mu     sync.Mutex
	status OperationalStatus
	stats  Counters
	queue  chan job
}

var processProbe atomic.Pointer[probe]

func newProbe(state string, configured bool, q chan job) *probe {
	p := &probe{status: OperationalStatus{State: state, Configured: configured}, queue: q}
	processProbe.Store(p)
	return p
}
func Current(admin bool) OperationalStatus {
	p := processProbe.Load()
	if p == nil {
		return OperationalStatus{State: "not_started"}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.status
	// Counts combine all projects and must stay restricted to the operator.
	if admin && p.queue != nil {
		c := p.stats
		c.Queued = len(p.queue)
		c.Capacity = cap(p.queue)
		s.Stats = &c
	}
	return s
}
func (p *probe) state(s string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status.State = s
}
func (p *probe) result(stage string, j job) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.status.State == "stopped" {
		return
	}
	now := time.Now().UTC()
	switch stage {
	case "unmapped":
		p.stats.Unmapped++
		return
	case "accepted":
		if j.signal == signalMetrics {
			p.stats.Metrics += uint64(j.rows)
		} else {
			p.stats.Logs += uint64(j.rows)
		}
		p.status.State = "exporting"
		p.status.LastAccepted = &now
		return
	case "queue":
		p.stats.Dropped += uint64(j.rows)
	default:
		p.stats.Failed += uint64(j.rows)
	}
	p.status.State = "degraded"
	p.status.FailureStage = stage
	p.status.LastFailure = &now
}

// HTTP 200 can still reject part of a batch. Count that batch as failed
// instead of treating every row as accepted.
func checkResponse(path string, body []byte) error {
	if len(body) == 0 {
		return nil
	}
	if path == "/v1/logs" {
		var v collectorlogsv1.ExportLogsServiceResponse
		if err := proto.Unmarshal(body, &v); err != nil {
			return err
		}
		if v.GetPartialSuccess().GetRejectedLogRecords() > 0 {
			return errors.New("collector rejected log records")
		}
		return nil
	}
	var v collectormetricsv1.ExportMetricsServiceResponse
	if err := proto.Unmarshal(body, &v); err != nil {
		return err
	}
	if v.GetPartialSuccess().GetRejectedDataPoints() > 0 {
		return errors.New("collector rejected metric points")
	}
	return nil
}
