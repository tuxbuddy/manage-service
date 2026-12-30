package main

import (
	"fmt"
	"math"
)

// Counters belong to the one replica that served this scrape. Never subtract
// snapshots across replicas or treat an older server's absent fields as zero.
type auditWriteSample struct {
	Submitted     uint64 `json:"submitted_total"`
	Confirmed     uint64 `json:"confirmed_total"`
	Pending       uint64 `json:"pending"`
	HTTPDropped   uint64 `json:"http_dropped_total"`
	Errors        uint64 `json:"write_errors_total"`
	Deferred      uint64 `json:"deferred_total"`
	Recovered     uint64 `json:"recovered_total"`
	RetryPending  uint64 `json:"retry_pending"`
	Unconfirmed   uint64 `json:"unconfirmed_total"`
	RetryOverflow uint64 `json:"retry_overflow_total"`
}

func auditSnapshot(values map[string]float64) *auditWriteSample {
	var s auditWriteSample
	for key, dst := range map[string]*uint64{
		"queue_dropped_total":        &s.HTTPDropped,
		"write_submitted_total":      &s.Submitted,
		"write_confirmed_total":      &s.Confirmed,
		"write_pending":              &s.Pending,
		"write_errors_total":         &s.Errors,
		"write_deferred_total":       &s.Deferred,
		"write_recovered_total":      &s.Recovered,
		"write_retry_pending":        &s.RetryPending,
		"write_unconfirmed_total":    &s.Unconfirmed,
		"write_retry_overflow_total": &s.RetryOverflow,
	} {
		raw, ok := values["app_audit_"+key]
		if !ok || raw < 0 || raw >= 1<<53 || math.Trunc(raw) != raw {
			return nil
		}
		*dst = uint64(raw)
	}
	if s.Submitted != s.Confirmed+s.Pending+s.Unconfirmed+s.HTTPDropped ||
		s.Deferred != s.Recovered+s.RetryPending+s.Unconfirmed ||
		s.RetryOverflow > s.Unconfirmed || s.RetryPending > s.Pending ||
		s.Recovered > s.Confirmed || (s.Deferred == 0) != (s.Errors == 0) {
		return nil
	}
	return &s
}

func printAuditWrites(q queueSummary) {
	fmt.Printf("audit write snapshots: %d/%d complete\n", q.AuditWriteSamples, q.Samples)
	if q.AuditWrites == nil {
		fmt.Println("WARN: last sample cannot verify audit writes (no complete snapshot)")
		return
	}
	s := q.AuditWrites
	fmt.Printf("audit (last sampled replica, since startup): submitted=%d confirmed=%d pending=%d "+
		"queue_dropped=%d failed_attempts=%d deferred=%d retry_pending=%d recovered=%d "+
		"unconfirmed=%d including_retry_overflow=%d\n",
		s.Submitted, s.Confirmed, s.Pending, s.HTTPDropped, s.Errors, s.Deferred, s.RetryPending, s.Recovered, s.Unconfirmed, s.RetryOverflow)
}
