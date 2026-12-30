package bpftelemetry

import (
	"sync"
	"time"
)

// HistogramWriteStatus is per replica, since process start. Never include
// project, agent, request identifiers or raw database errors.
type HistogramWriteStatus struct {
	Rollups     bool       `json:"rollups_enabled"`
	Accepted    uint64     `json:"accepted_total"`
	Duplicates  uint64     `json:"duplicate_total"`
	Failed      uint64     `json:"failed_total"`
	LastFailure *time.Time `json:"last_failure,omitempty"`
}

var histogramWrites struct {
	sync.Mutex
	status HistogramWriteStatus
}

func HistogramWrites() HistogramWriteStatus {
	histogramWrites.Lock()
	defer histogramWrites.Unlock()
	result := histogramWrites.status
	result.Rollups = rollupEnabled()
	return result
}

func recordHistogramWrite(inserted bool, err error) {
	histogramWrites.Lock()
	defer histogramWrites.Unlock()
	totals := &histogramWrites.status
	switch {
	case err != nil:
		at := time.Now().UTC()
		totals.Failed++
		totals.LastFailure = &at
	case inserted:
		totals.Accepted++
	default:
		totals.Duplicates++
	}
}
