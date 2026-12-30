package plugindata

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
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
	Reconciled        uint64 `json:"external_reconciled_total"`
	Unavailable       uint64 `json:"external_unavailable_total"`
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

func (s *Service) storeUpload(ctx context.Context, project uint64, id string, raw []byte, rows []*model.InstancePluginData) (dao.PluginUploadResult, time.Time, error) {
	if len(rows) == 0 {
		return dao.PluginUploadResult{}, time.Time{}, nil
	}
	if id == "" {
		err := s.insertRows(ctx, rows)
		if err == nil {
			uploads.Lock()
			uploads.counts.Unmarked++
			uploads.Unlock()
		}
		return dao.PluginUploadResult{}, time.Time{}, err
	}
	var external *dao.PluginExternal
	var received time.Time
	configured := conf.GlobalConfig != nil && conf.GlobalConfig.ClickHouse.URL != ""
	if s.ch != nil && !s.ch.uploadReady || s.ch == nil && configured {
		uploads.Lock()
		uploads.counts.Unavailable++
		uploads.Unlock()
		return dao.PluginUploadResult{}, time.Time{}, errors.New("ClickHouse plugin upload reference unavailable")
	}
	if s.ch != nil {
		external = &dao.PluginExternal{Insert: s.ch.insert, Confirm: func(ctx context.Context, agent uint64, ref string, count int) (bool, error) {
			var err error
			received, err = s.ch.confirmUpload(ctx, agent, ref, count)
			return err == nil, err
		}}
	}
	result, err := s.rows.InsertUpload(ctx, project, id, sha256.Sum256(raw), rows, external)
	uploads.Lock()
	defer uploads.Unlock()
	if result.Evicted {
		uploads.counts.Evictions++
	}
	switch {
	case errors.Is(err, dao.ErrPluginUploadConflict):
		uploads.counts.Conflicts++
	case errors.Is(err, dao.ErrPluginExternalUnknown):
		uploads.counts.ExternalUnknown++
	case err != nil:
		// No confirmation, including an unavailable control database.
	case result.Duplicate:
		uploads.counts.Duplicates++
		uploads.counts.Suppressed += uint64(len(rows))
		if result.Reconciled {
			uploads.counts.Reconciled++
		}
	default:
		uploads.counts.Marked++
	}
	return result, received, err
}
