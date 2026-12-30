package ingestguard

import "sync"

// OpsPullStatus is scoped to one server process. Count only successful
// service results. No counter implies that the Agent received or ran a task.
type OpsPullStatus struct {
	Idle             uint64 `json:"no_pending_total"`
	EmptyAfterLookup uint64 `json:"pending_empty_total"`
	WithTasks        uint64 `json:"with_tasks_total"`
	Targets          uint64 `json:"targets_total"`
}

type pullCounts struct {
	mu     sync.Mutex
	totals OpsPullStatus
}

func (p *pullCounts) add(pending bool, targets int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case targets > 0:
		p.totals.WithTasks++
		p.totals.Targets += uint64(targets)
	case pending:
		p.totals.EmptyAfterLookup++
	default:
		p.totals.Idle++
	}
}

func (p *pullCounts) snapshot() OpsPullStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.totals
}

var receivedPulls pullCounts

// ObserveOpsPull records a completed service call, before network delivery.
func ObserveOpsPull(pending bool, targets int) {
	receivedPulls.add(pending, targets)
}

// OpsPullSnapshot returns a coherent copy, including on SQLite.
func OpsPullSnapshot() OpsPullStatus {
	return receivedPulls.snapshot()
}
