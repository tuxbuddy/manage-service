package metric

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Host replay protection only covers the regular collector's time-stamped,
// source-tagged snapshots. Other producers may intentionally emit identical
// events and must retain their original ingestion semantics.
type IngestResult struct {
	Accepted     int  `json:"accepted"`
	Inserted     int  `json:"inserted"`
	Deduplicated int  `json:"deduplicated"`
	Protected    bool `json:"replay_protected"`
}

type HostReplayStatus struct {
	Batches          uint64     `json:"checked_batches_total"`
	Replays          uint64     `json:"replayed_batches_total"`
	Samples          uint64     `json:"deduplicated_samples_total"`
	Last             *time.Time `json:"last_replay,omitempty"`
	ReceiptLimit     int        `json:"receipt_limit"`
	ReceiptHours     int        `json:"receipt_hours"`
	ArchiveBuckets   int        `json:"archive_buckets"`
	ArchivePerBucket int        `json:"archive_per_bucket"`
	ArchiveHits      uint64     `json:"archive_hits_total"`
	ArchiveEvictions uint64     `json:"archive_evictions_total"`
}

var hostReplay struct {
	sync.Mutex
	totals HostReplayStatus
}

func HostReplaySnapshot() HostReplayStatus {
	hostReplay.Lock()
	defer hostReplay.Unlock()
	snapshot := hostReplay.totals
	snapshot.ReceiptHours = int(dao.HostReceiptLifetime / time.Hour)
	snapshot.ReceiptLimit = dao.HostReceiptLimit
	snapshot.ArchiveBuckets = dao.HostReplayBuckets
	snapshot.ArchivePerBucket = dao.HostReplayPerBucket
	return snapshot
}

func recordHostBatch(out dao.HostBatchResult) {
	hostReplay.Lock()
	defer hostReplay.Unlock()
	hostReplay.totals.Batches++
	if out.ArchiveHit {
		hostReplay.totals.ArchiveHits++
	}
	if out.ArchiveEvicted {
		hostReplay.totals.ArchiveEvictions++
	}
	skip := out.Duplicates
	if skip > 0 {
		t := time.Now().UTC()
		hostReplay.totals.Last = &t
		hostReplay.totals.Replays++
		hostReplay.totals.Samples += uint64(skip)
	}
}

// v0.5 and v0.6 append fresh measurements to a failed request. Identify the
// original prefix by its exact contents, never by metric name and time alone.
// Encoding complete maps avoids collisions in the legacy string tag format.
func hostBatchPrefixes(samples []Sample, now time.Time, store string) [][sha256.Size]byte {
	if len(samples) < 3 {
		return nil
	}
	tags := samples[0].Tags
	boot, node := tags["boot_id"], tags["node"]
	if strings.TrimSpace(boot) == "" && strings.TrimSpace(node) == "" {
		return nil
	}
	cpu, self, uptime := false, false, false
	for _, row := range samples {
		if row.TS <= 0 || row.TS > now.Add(10*time.Minute).Unix() || row.Tags["boot_id"] != boot || row.Tags["node"] != node || math.IsNaN(row.Value) || math.IsInf(row.Value, 0) {
			return nil
		}
		switch row.Metric {
		case "cpu_count":
			cpu = true
		case "agent_goroutines":
			self = true
		case "agent_uptime_seconds":
			uptime = row.Value >= 0
		}
	}
	if !cpu || !self || !uptime {
		return nil
	}
	// The cumulative hash is linear in the input even with a full backlog.
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	if err := encoder.Encode([]string{"host-batch-v1", store}); err != nil {
		return nil
	}
	prefixes := make([][sha256.Size]byte, len(samples))
	for i := range samples {
		if err := encoder.Encode(&samples[i]); err != nil {
			return nil
		}
		hash.Sum(prefixes[i][:0])
	}
	return prefixes
}

func (s *Service) insertBatch(ctx context.Context, samples []Sample, rows []*model.MetricSample, now time.Time, result *IngestResult) error {
	if len(samples) != len(rows) {
		return apperrors.BadRequest("cannot acknowledge a partial metric batch")
	}
	result.Accepted = len(samples) // keep the pre-existing HTTP field
	result.Inserted = len(rows)
	store := "sql"
	var external func(context.Context, []*model.MetricSample) error
	if s.ch != nil {
		store = "clickhouse/" + s.ch.database + "/" + s.ch.table
		external = s.ch.Insert
	}
	prefixes := hostBatchPrefixes(samples, now, store)
	if prefixes == nil {
		return s.InsertSamples(ctx, rows)
	}
	out, err := s.metrics.InsertHostBatch(ctx, rows, prefixes, external)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "insert metrics and receipt failed", err)
	}
	skip := out.Duplicates
	result.Protected = true
	result.Deduplicated = skip
	result.Inserted -= skip
	recordHostBatch(out)
	if skip < len(rows) {
		s.afterInsert(ctx, rows[skip:])
	}
	return nil
}
