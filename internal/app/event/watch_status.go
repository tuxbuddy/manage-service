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

type WatchStatus struct {
	Presence ScanStatus `json:"presence"`
	Tasks    ScanStatus `json:"tasks"`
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
