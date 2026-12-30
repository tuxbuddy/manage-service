package plugindata

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// UploadStatus is process-wide. A receipt confirms the original rows, not
// the completion of the subsequent numeric metric projections.
type UploadStatus struct {
	Marked            uint64 `json:"stored_batches_total"`
	Unmarked          uint64 `json:"unmarked_batches_total"`
	Duplicates        uint64 `json:"replayed_batches_total"`
	Suppressed        uint64 `json:"deduplicated_rows_total"`
	Conflicts         uint64 `json:"conflicts_total"`
	Evictions         uint64 `json:"evictions_total"`
	FailedProjections uint64 `json:"projection_failures_total"`
	ExternalUnknown   uint64 `json:"external_unconfirmed_total"`
	ReceiptLimit      int    `json:"receipt_limit"`
	ReceiptSeconds    int    `json:"receipt_seconds"`
}

var uploads struct {
	sync.Mutex
	counts UploadStatus
}

func UploadSnapshot() UploadStatus {
	uploads.Lock()
	defer uploads.Unlock()
	snapshot := uploads.counts
	snapshot.ReceiptLimit = dao.PluginReceiptLimit
	snapshot.ReceiptSeconds = int(dao.PluginReceiptLifetime / time.Second)
	return snapshot
}

func (s *Service) storeUpload(ctx context.Context, project uint64, id string, raw []byte, rows []*model.InstancePluginData) (bool, error) {
	if len(rows) == 0 {
		return false, nil
	}
	if id == "" {
		err := s.insertRows(ctx, rows)
		if err == nil {
			uploads.Lock()
			uploads.counts.Unmarked++
			uploads.Unlock()
		}
		return false, err
	}
	sent := false
	var send func(context.Context, []*model.InstancePluginData) error
	if s.ch != nil {
		send = func(ctx context.Context, group []*model.InstancePluginData) error {
			sent = true
			return s.ch.Insert(ctx, group)
		}
	}
	result, err := s.rows.InsertUpload(ctx, project, id, sha256.Sum256(raw), rows, send)
	uploads.Lock()
	defer uploads.Unlock()
	switch {
	case errors.Is(err, dao.ErrPluginUploadConflict):
		uploads.counts.Conflicts++
	case err != nil:
		if sent {
			uploads.counts.ExternalUnknown++
		}
	case result.Duplicate:
		uploads.counts.Duplicates++
		uploads.counts.Suppressed += uint64(len(rows))
	default:
		uploads.counts.Marked++
		if result.Evicted {
			uploads.counts.Evictions++
		}
	}
	return result.Duplicate, err
}
