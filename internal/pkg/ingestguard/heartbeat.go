package ingestguard

import (
	"sync"
	"time"
)

// HeartbeatOutcome partitions calls reaching the storage decision. Authentication,
// queue refusals and other requests rejected before the service are excluded.
type HeartbeatOutcome uint8

const (
	HeartbeatUnconfirmed HeartbeatOutcome = iota
	HeartbeatWritten
	HeartbeatDirect // included in Written
	HeartbeatReused
	HeartbeatSuperseded
	HeartbeatEquivalent
	HeartbeatRejected
)

// HeartbeatStorageStatus counts calls since process start, across projects.
// Unconfirmed includes errors with an unknown commit outcome.
type HeartbeatStorageStatus struct {
	Completed       uint64     `json:"completed_total"`
	Written         uint64     `json:"written_total"`
	Direct          uint64     `json:"direct_total"`
	Reused          uint64     `json:"reused_total"`
	Superseded      uint64     `json:"superseded_total"`
	Equivalent      uint64     `json:"equivalent_total"`
	Rejected        uint64     `json:"rejected_total"`
	Unconfirmed     uint64     `json:"unconfirmed_total"`
	LastUnconfirmed *time.Time `json:"last_unconfirmed_at,omitempty"`
}

type heartbeatCounter struct {
	mu     sync.Mutex
	status HeartbeatStorageStatus
}

func (c *heartbeatCounter) record(result HeartbeatOutcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := &c.status
	v.Completed++
	switch result {
	case HeartbeatDirect:
		v.Direct++
		v.Written++
	case HeartbeatWritten:
		v.Written++
	case HeartbeatReused:
		v.Reused++
	case HeartbeatSuperseded:
		v.Superseded++
	case HeartbeatEquivalent:
		v.Equivalent++
	case HeartbeatRejected:
		v.Rejected++
	default:
		v.Unconfirmed++
		now := time.Now().UTC()
		v.LastUnconfirmed = &now
	}
}

func (c *heartbeatCounter) snapshot() HeartbeatStorageStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.status
	if v.LastUnconfirmed != nil {
		at := *v.LastUnconfirmed
		v.LastUnconfirmed = &at
	}
	return v
}

var heartbeatStorage heartbeatCounter

func RecordHeartbeat(outcome HeartbeatOutcome) {
	heartbeatStorage.record(outcome)
}

func HeartbeatStorageSnapshot() HeartbeatStorageStatus {
	return heartbeatStorage.snapshot()
}
