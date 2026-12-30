package dao

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// One byte of the existing digest selects a page. At most two pages are
	// read per call, independent of agent uptime and backlog length.
	HostReplayBuckets = 256
	// Even with 19-digit counts and timestamps this fits a MySQL TEXT.
	HostReplayPerBucket = 384
)

// HostBatchResult describes only committed work.
type HostBatchResult struct {
	Duplicates     int
	ArchiveHit     bool
	ArchiveEvicted bool
}

func receiptBucket(item hostReceipt) (uint16, error) {
	var digest [sha256.Size]byte
	if item.Count <= 0 || item.At <= 0 || len(item.SHA) != hex.EncodedLen(len(digest)) {
		return 0, gorm.ErrInvalidData
	}
	if _, err := hex.Decode(digest[:], []byte(item.SHA)); err != nil || item.SHA != hex.EncodeToString(digest[:]) {
		return 0, gorm.ErrInvalidData
	}
	return uint16(digest[0]), nil
}

// Read only after acquiring the agent's hot row, before writing samples.
// This is the first consistent read in the transaction. No missing-key
// FOR UPDATE locks are needed on other agents' empty pages in MySQL.
func checkReplayPages(tx *gorm.DB, agent uint64, current hostReceipt, displaced *hostReceipt, now time.Time) (hit, evicted bool, err error) {
	search, err := receiptBucket(current)
	if err != nil {
		return false, false, err
	}
	keys := []uint16{search}
	var dest uint16
	if displaced != nil {
		dest, err = receiptBucket(*displaced)
		if err != nil {
			return false, false, err
		}
		if dest != search {
			keys = append(keys, dest)
		}
	}
	var pages []model.MetricUploadReplayPage
	if err := tx.Where("agent_id = ? AND bucket IN ?", agent, keys).Find(&pages).Error; err != nil {
		return false, false, err
	}
	cutoff := now.Add(-HostReceiptLifetime).Unix()
	var keep []hostReceipt
	for _, page := range pages {
		var items []hostReceipt
		if err := json.Unmarshal([]byte(page.Recent), &items); err != nil {
			return false, false, err
		}
		if items == nil || len(items) > HostReplayPerBucket {
			return false, false, gorm.ErrInvalidData
		}
		for _, item := range items {
			bucket, err := receiptBucket(item)
			if err != nil || bucket != page.Bucket {
				return false, false, gorm.ErrInvalidData
			}
			if item.At <= cutoff {
				continue
			}
			if item.SHA == current.SHA && item.Count == current.Count {
				hit = true
			}
			if displaced != nil && bucket == dest && item.SHA != displaced.SHA {
				keep = append(keep, item)
			}
		}
	}
	// A complete repeat must not rotate either list or extend the TTL.
	if hit || displaced == nil {
		return hit, false, nil
	}
	if len(keep) == HostReplayPerBucket {
		evicted = true
		keep = keep[1:]
	}
	// Oldest displacement first. Retain the original commit time.
	raw, err := json.Marshal(append(keep, *displaced))
	if err != nil {
		return false, false, err
	}
	row := model.MetricUploadReplayPage{AgentID: agent, Bucket: dest, Recent: string(raw)}
	changed := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "agent_id"}, {Name: "bucket"}},
		DoUpdates: clause.AssignmentColumns([]string{"recent"}),
	}).Create(&row)
	if changed.Error != nil {
		return false, false, changed.Error
	}
	// An update appends a different receipt. MySQL counts a changed upsert as two.
	if changed.RowsAffected != 1 && !(tx.Name() == "mysql" && changed.RowsAffected == 2) {
		return false, false, incomplete(receiptPart)
	}
	return false, evicted, nil
}
