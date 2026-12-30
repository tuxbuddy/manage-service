package dao

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Only acknowledged host batches are retained, never a per-sample or
// per-request table. The agent sends its pending samples before fresh ones.
const (
	HostReceiptLimit    = 16
	HostReceiptLifetime = 24 * time.Hour
)

type hostReceipt struct {
	Count int    `json:"count"`
	SHA   string `json:"sha"`
	At    int64  `json:"at"`
}

// Match only a complete previous batch, including timestamps, labels, values
// and order. An unrelated sample at the same timestamp must remain visible.
func matchHostReceipt(raw string, prefixes [][sha256.Size]byte, now time.Time) (int, string, *hostReceipt, error) {
	var history []hostReceipt
	if err := json.Unmarshal([]byte(raw), &history); err != nil {
		return 0, "", nil, err
	}
	if history == nil || len(history) > HostReceiptLimit || len(prefixes) == 0 {
		return 0, "", nil, gorm.ErrInvalidData
	}
	oldest := now.Add(-HostReceiptLifetime).Unix()
	keep := make([]hostReceipt, 1, HostReceiptLimit)
	keep[0] = hostReceipt{Count: len(prefixes), SHA: hex.EncodeToString(prefixes[len(prefixes)-1][:]), At: now.Unix()}
	matched := 0
	var displaced *hostReceipt
	for _, item := range history {
		if _, err := receiptBucket(item); err != nil {
			return 0, "", nil, gorm.ErrInvalidData
		}
		if item.At <= oldest {
			continue
		}
		if item.Count <= len(prefixes) && item.Count > matched && item.SHA == hex.EncodeToString(prefixes[item.Count-1][:]) {
			matched = item.Count
		}
		if len(keep) < HostReceiptLimit {
			keep = append(keep, item)
		} else {
			displaced = &item
		}
	}
	if matched == len(prefixes) {
		// An identical repeat must not renew its own expiration or evict
		// genuine new batches belonging to other sources on the same ID.
		return matched, raw, nil, nil
	}
	encoded, err := json.Marshal(keep)
	return matched, string(encoded), displaced, err
}

// InsertHostBatch matches recently committed prefixes and older exact batches.
// Serializing on a per-agent row also protects concurrent requests landing
// on different service replicas. SQL samples and their receipt commit together.
// With ClickHouse, the control DB can only record a confirmed external write;
// the two databases do not share a transaction.
func (r *MetricRepository) InsertHostBatch(ctx context.Context, rows []*model.MetricSample, prefixes [][sha256.Size]byte,
	external func(context.Context, []*model.MetricSample) error) (HostBatchResult, error) {
	if len(rows) == 0 || len(prefixes) != len(rows) || rows[0] == nil || rows[0].AgentID == 0 {
		return HostBatchResult{}, gorm.ErrInvalidData
	}
	id := rows[0].AgentID
	for _, row := range rows {
		if row == nil || row.AgentID != id || row.ID != 0 {
			return HostBatchResult{}, gorm.ErrInvalidData
		}
	}
	g := r.db.WithContext(ctx)
	if _, nested := g.Statement.ConnPool.(gorm.TxCommitter); nested {
		return HostBatchResult{}, errors.New("host receipts require ownership of the write transaction")
	}
	sqlite := g.Dialector.Name() == "sqlite"
	var result HostBatchResult
	write := func() (bool, error) {
		result = HostBatchResult{}
		sent := false
		safe, err := attemptWriteTransaction(g, func(tx *gorm.DB) error {
			lookup := tx
			if !sqlite {
				lookup = tx.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			// Establish the row before taking the read lock. SQLite acquires
			// the WAL writer here, even when there is already a receipt.
			seed := model.MetricUploadReceipt{AgentID: id, Recent: "[]"}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&seed).Error; err != nil {
				return err
			}
			var previous model.MetricUploadReceipt
			if err := lookup.Where("agent_id = ?", id).Take(&previous).Error; err != nil {
				return err
			}
			now := time.Now().UTC()
			skip, next, displaced, err := matchHostReceipt(previous.Recent, prefixes, now)
			if err != nil {
				return err
			}
			result.Duplicates = skip
			if skip == len(rows) {
				return nil
			}
			// Check the full batch before displacing any recent receipt. An old
			// exact hit must also win over a shorter, more recent prefix.
			current := hostReceipt{Count: len(rows), SHA: hex.EncodeToString(prefixes[len(rows)-1][:]), At: now.Unix()}
			hit, evicted, err := checkReplayPages(tx, id, current, displaced, now)
			if err != nil {
				return err
			}
			if hit {
				result = HostBatchResult{Duplicates: len(rows), ArchiveHit: true}
				return nil
			}
			result.ArchiveEvicted = evicted
			// Stage the receipt before writing. The transaction is rolled
			// back even if only the last chunk fails.
			changed := tx.Model(&model.MetricUploadReceipt{}).Where("agent_id = ?", id).Update("recent", next)
			if changed.Error != nil {
				return changed.Error
			}
			if changed.RowsAffected != 1 {
				return errors.Join(gorm.ErrRecordNotFound, incomplete(receiptPart))
			}
			if external != nil {
				sent = true
				return external(ctx, rows[skip:])
			}
			pending := make([]model.MetricSample, len(rows)-skip)
			for i, row := range rows[skip:] {
				pending[i] = *row
			}
			if err := exactInsert(tx, metricPart, &pending, len(pending)); err != nil {
				return err
			}
			if g.Name() == "postgres" {
				return cachePostgres(tx, rows[skip:])
			}
			return nil
		})
		// Even a confirmed rollback of the relational metadata says nothing
		// about the fate of an external write. Never offer safe replay then.
		return rawBatchOutcome(safe && !sent, err)
	}
	var err error
	if sqlite {
		err = withSQLiteWriter(ctx, g, write)
	} else {
		_, err = write()
	}
	if err != nil {
		return HostBatchResult{}, err
	}
	if external == nil && result.Duplicates < len(rows) && g.Name() != "postgres" {
		r.refreshLatest(ctx, rows[result.Duplicates:])
	}
	return result, nil
}
