package tuxbuddy

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	MaxBatchTargets  = 10_000
	MaxBatchProjects = 128
	MaxConcurrency   = 16
)

// ObserverForProject must use a trusted project -> credential mapping. The
// provider runs once per project before any samples are taken. The observer
// may be called concurrently and should honor context cancellation.
type ObserverForProject func(context.Context, int64) (Observer, error)

// BatchOptions limits simultaneous observation calls across all projects.
// Zero selects four. Use one to serialize calls on rate-limited networks.
type BatchOptions struct{ Concurrency int }

// BatchReport preserves project and target order. Each project's ObservedAt
// is its earliest sample. Raw results include observations. Use the fuxi
// report projection before emitting evidence to users or build logs.
type BatchReport struct {
	Projects   []Report `json:"projects"`
	CheckedAt  int64    `json:"checked_at"`
	ValidUntil int64    `json:"valid_until"`
}

// ReadyAt requires every part of the original batch to be current.
func (b BatchReport) ReadyAt(now time.Time) bool {
	if len(b.Projects) == 0 || b.CheckedAt <= 0 || now.Unix() < b.CheckedAt || now.Unix() > b.ValidUntil {
		return false
	}
	for _, p := range b.Projects {
		if !p.ReadyAt(now) || p.CheckedAt > b.CheckedAt || p.ValidUntil < b.ValidUntil {
			return false
		}
	}
	return true
}

// ValidateBatch accepts one nonempty Plan per project, allowing more than
// MaxAgents in a plan. Reject duplicates across chunk boundaries as well.
func ValidateBatch(plans []Plan) error {
	if len(plans) == 0 || len(plans) > MaxBatchProjects {
		return ErrInvalidArgument
	}
	seen := make(map[int64]bool, len(plans))
	total := 0
	for _, p := range plans {
		if p.ProjectID <= 0 || seen[p.ProjectID] || len(p.Targets) == 0 || len(p.Targets) > MaxBatchTargets-total {
			return ErrInvalidArgument
		}
		seen[p.ProjectID] = true
		total += len(p.Targets)
		ids := make(map[int64]bool, len(p.Targets))
		for _, t := range p.Targets {
			if ids[t.AgentID] {
				return ErrInvalidArgument
			}
			ids[t.AgentID] = true
		}
		for start := 0; start < len(p.Targets); start += MaxAgents {
			chunk := p
			chunk.Targets = p.Targets[start:min(start+MaxAgents, len(p.Targets))]
			if err := chunk.Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

type sampleJob struct {
	project  int
	observer Observer
	plan     Plan
	report   Report
}

// PreflightBatch validates all inputs before dialing and caps fan-out.
// A blocked host returns complete evidence plus ErrNotReady. Provider,
// cancellation, freshness and transport failures never return partial data.
func PreflightBatch(ctx context.Context, provider ObserverForProject, plans []Plan, opts BatchOptions) (BatchReport, error) {
	var zero BatchReport
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if provider == nil || opts.Concurrency < 0 || opts.Concurrency > MaxConcurrency {
		return zero, ErrInvalidArgument
	}
	if err := ValidateBatch(plans); err != nil {
		return zero, err
	}
	workers := opts.Concurrency
	if workers == 0 {
		workers = 4
	}
	var jobs []sampleJob
	for i, p := range plans {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		o, err := provider(ctx, p.ProjectID)
		if err != nil {
			return zero, err
		}
		if o == nil {
			return zero, ErrCredential
		}
		for start := 0; start < len(p.Targets); start += MaxAgents {
			chunk := p
			chunk.Targets = p.Targets[start:min(start+MaxAgents, len(p.Targets))]
			jobs = append(jobs, sampleJob{project: i, observer: o, plan: chunk})
		}
	}
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	queue := make(chan *sampleJob, len(jobs))
	for i := range jobs {
		queue <- &jobs[i]
	}
	close(queue)
	var wg sync.WaitGroup
	for range min(workers, len(jobs)) {
		wg.Go(func() {
			for job := range queue {
				if work.Err() != nil {
					return
				}
				r, err := Preflight(work, job.observer, job.plan)
				if err != nil && (!errors.Is(err, ErrNotReady) || len(r.Results) == 0) {
					if errors.Is(err, ErrNotReady) {
						err = ErrInvalidResponse
					}
					cancel(err)
					return
				}
				job.report = r
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := context.Cause(work); err != nil {
		return zero, err
	}
	return mergeSamples(plans, jobs, time.Now())
}

func mergeSamples(plans []Plan, jobs []sampleJob, now time.Time) (BatchReport, error) {
	b := BatchReport{Projects: make([]Report, len(plans)), CheckedAt: now.Unix()}
	blocked := false
	for i, job := range jobs {
		r := job.report
		if r.CheckedAt > now.Unix() || r.ProjectID != job.plan.ProjectID || len(r.Results) != len(job.plan.Targets) {
			return BatchReport{}, ErrInvalidResponse
		}
		if r.ValidUntil == 0 {
			blocked = true
		} else if !r.ReadyAt(now) {
			return BatchReport{}, ErrInvalidResponse
		}
		p := &b.Projects[job.project]
		if p.ProjectID == 0 {
			p.ProjectID, p.ObservedAt, p.CheckedAt, p.ValidUntil = r.ProjectID, r.ObservedAt, b.CheckedAt, r.ValidUntil
			p.Results = make([]Result, 0, len(plans[job.project].Targets))
		}
		p.ObservedAt = min(p.ObservedAt, r.ObservedAt)
		p.ValidUntil = min(p.ValidUntil, r.ValidUntil)
		p.Results = append(p.Results, r.Results...)
		if i == 0 || r.ValidUntil < b.ValidUntil {
			b.ValidUntil = r.ValidUntil
		}
	}
	if blocked {
		return b, ErrNotReady
	}
	if !b.ReadyAt(now) {
		return BatchReport{}, ErrInvalidResponse
	}
	return b, nil
}
