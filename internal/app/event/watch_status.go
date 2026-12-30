package event

import (
	"errors"
	"sync"
	"time"
)

// ScanStatus describes this process only. A completed scan does not imply
// that any webhook was applicable, delivered or acknowledged.
type ScanStatus struct {
	Completed     uint64     `json:"completed_total"`
	Failed        uint64     `json:"failed_total"`
	Consecutive   uint64     `json:"consecutive_failures"`
	LastCompleted *time.Time `json:"last_completed_at,omitempty"`
	LastFailure   *time.Time `json:"last_failure_at,omitempty"`
	Stage         string     `json:"last_failure_stage,omitempty"`
}

// TerminalRecovery reports observations on this process. A missing match
// can be observed by more than one live replica. It is not a delivery ack.
type TerminalRecovery struct {
	OverlapSeconds uint64     `json:"overlap_seconds"`
	Missing        uint64     `json:"missing_matches_total"`
	Historical     uint64     `json:"older_matches_total"`
	Pages          uint64     `json:"older_pages_total"`
	LastFound      *time.Time `json:"last_missing_at,omitempty"`
	LastThrough    *time.Time `json:"last_sweep_through,omitempty"`
}

func (m *watchCounts) recordLate(n int, older bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	r := &m.status.Recovery
	r.Missing += uint64(n)
	if older {
		r.Historical += uint64(n)
	}
	r.LastFound = &now
}

func (m *watchCounts) recordPage(through time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := &m.status.Recovery
	r.Pages++
	if !through.IsZero() {
		r.LastThrough = &through
	}
}

type WatchStatus struct {
	Recovery TerminalRecovery `json:"task_recovery"`
	Presence ScanStatus       `json:"presence"`
	Tasks    ScanStatus       `json:"tasks"`
}

var (
	errSubscriptionLookup = errors.New("subscription filter lookup failed")
	errDeliveryWrite      = errors.New("delivery enqueue failed")
	localWatches          watchCounts
)

type watchCounts struct {
	mu     sync.Mutex
	status WatchStatus
}

func (m *watchCounts) finish(tasks bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	item := &m.status.Presence
	if tasks {
		item = &m.status.Tasks
	}
	if err == nil {
		item.Completed++
		item.Consecutive = 0
		item.LastCompleted = &now
		return
	}
	item.Failed++
	item.Consecutive++
	item.LastFailure = &now
	switch {
	case errors.Is(err, errSubscriptionLookup):
		item.Stage = "subscriptions"
	case errors.Is(err, errDeliveryWrite):
		item.Stage = "enqueue"
	default:
		item.Stage = "scan"
	}
}

func (m *watchCounts) snapshot() WatchStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := m.status
	result.Recovery.OverlapSeconds = uint64(recentWindow / time.Second)
	if stamp := result.Recovery.LastFound; stamp != nil {
		v := *stamp
		result.Recovery.LastFound = &v
	}
	if stamp := result.Recovery.LastThrough; stamp != nil {
		v := *stamp
		result.Recovery.LastThrough = &v
	}
	// A view is independent of the next scan and cannot mutate its timestamps.
	for _, status := range []*ScanStatus{&result.Presence, &result.Tasks} {
		if status.LastCompleted != nil {
			v := *status.LastCompleted
			status.LastCompleted = &v
		}
		if status.LastFailure != nil {
			v := *status.LastFailure
			status.LastFailure = &v
		}
	}
	return result
}

// WatchSnapshot excludes message texts, addresses and subscription data.
func WatchSnapshot() WatchStatus { return localWatches.snapshot() }
