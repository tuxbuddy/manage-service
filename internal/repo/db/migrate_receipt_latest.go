package db

import (
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

// Receipt writers before this repair populated the epoch on private copies.
// This could leave either zero or a previous, positive timestamp in the cache.
// Keep newer values written concurrently and never infer a time from arrival.
func repairReceiptLatest() error {
	const name = "repairReceiptLatest"
	const page = 128
	for _, table := range []any{&model.MetricLatest{}, &model.MetricSample{}, &model.MetricUploadReceipt{}} {
		if !DB.Migrator().HasTable(table) {
			return nil
		}
	}
	done, err := repairRecorded(name)
	if err != nil || done {
		return err
	}

	// Bound this pass even if new agents join during an upgrade. Use the
	// agent/metric/epoch index to look up a matching real observation. When
	// retention already removed it, the read path hides the invalid entry.
	var high, after uint64
	if err := DB.Model(&model.MetricLatest{}).Select("COALESCE(MAX(id),0)").Scan(&high).Error; err != nil {
		return err
	}
	for after < high {
		var batch []struct {
			ID    uint64
			TS    int64
			Value float64
		}
		err := DB.Raw(`SELECT l.id, m.ts_unix AS ts, m.value
            FROM metric_latest l
            JOIN metric_samples m ON m.id = (
                SELECT s.id FROM metric_samples s
                WHERE s.agent_id=l.agent_id AND s.metric=l.metric
                    AND s.ts_unix>0 AND s.ts_unix>l.ts
                ORDER BY s.ts_unix DESC, s.id DESC LIMIT 1)
            WHERE l.id>? AND l.id<=? AND (l.ts<=0 OR EXISTS (
                SELECT 1 FROM metric_upload_receipts r WHERE r.agent_id=l.agent_id))
            ORDER BY l.id LIMIT ?`, after, high, page).Scan(&batch).Error
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		if err := DB.Transaction(func(tx *gorm.DB) error {
			now := time.Now().UTC()
			for _, row := range batch {
				if err := tx.Exec(`UPDATE metric_latest SET ts=?,value=?,updated_at=?
                    WHERE id=? AND ts<?`, row.TS, row.Value, now, row.ID, row.TS).Error; err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		after = batch[len(batch)-1].ID
	}
	return recordRepair(name)
}
