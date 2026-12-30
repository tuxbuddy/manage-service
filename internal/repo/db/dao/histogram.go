package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// InsertHistogram commits one immutable event and its derived relational rows
// together. One HTTP request can contain several events. Replaying an earlier
// successful event must never add its counts to an existing rollup again.
func (r *BPFTelemetryRepository) InsertHistogram(ctx context.Context, sample model.BPFHistogramSample,
	buckets []model.BPFHistogramBucket, rollups []*model.BPFHistogramRollup,
) (bool, error) {
	if sample.ID != 0 || sample.EventID == "" || sample.AgentID == 0 || len(buckets) == 0 || sample.BucketCount != len(buckets) {
		return false, gorm.ErrInvalidData
	}
	g := r.db.WithContext(ctx)
	if _, nested := g.Statement.ConnPool.(gorm.TxCommitter); nested {
		// A caller must not mirror a sample before its outer commit.
		return false, gorm.ErrInvalidTransaction
	}
	var inserted bool
	write := func() (bool, error) {
		inserted = false
		return attemptWriteTransaction(g, func(tx *gorm.DB) error {
			repo := BPFTelemetryRepository{db: tx}
			// Create can populate auto-increment IDs even after a later
			// statement rolled back. Never reuse them in a retry.
			row := sample
			ok, err := repo.InsertHistogramSample(ctx, &row)
			if err != nil {
				return err
			}
			if !ok {
				err := confirmHistogram(tx, sample, buckets)
				if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, gorm.ErrInvalidData) {
					return errors.Join(err, incomplete(histogramPart))
				}
				return err
			}
			if row.ID == 0 {
				return gorm.ErrInvalidData
			}
			rows := make([]model.BPFHistogramBucket, len(buckets))
			copy(rows, buckets)
			for i := range rows {
				rows[i].ID = 0
				rows[i].SampleID = row.ID
			}
			if err := exactInsert(tx, histogramPart, &rows, len(rows)); err != nil {
				return err
			}
			if len(rollups) > 0 {
				// The upsert adds counters. Retrying it outside this
				// transaction could double count already written batches.
				parts := make([]*model.BPFHistogramRollup, len(rollups))
				for i, base := range rollups {
					part := *base
					part.ID = 0
					parts[i] = &part
				}
				if err := repo.InsertRollups(ctx, parts); err != nil {
					return err
				}
			}
			inserted = true
			return nil
		})
	}
	var err error
	if g.Dialector.Name() == "sqlite" {
		err = withSQLiteWriter(ctx, g, write)
	} else {
		_, err = write()
	}
	return inserted && err == nil, err
}

// A pre-upgrade writer could commit a summary before inserting its
// buckets. Verify the raw event on a conflict instead of losing the only
// intact copy in a sender's spool. Never reapply an additive rollup on a
// conflict, since a legacy rollup has no event ID.
func confirmHistogram(tx *gorm.DB, sample model.BPFHistogramSample, expected []model.BPFHistogramBucket) error {
	var stored model.BPFHistogramSample
	err := tx.Select("id", "bucket_count", "total_count", "unit", "resource_id").
		Where("event_id = ? AND agent_id = ? AND kind = ?", sample.EventID, sample.AgentID, sample.Kind).
		Take(&stored).Error
	if err != nil {
		return err
	}
	if stored.BucketCount != len(expected) || stored.TotalCount != sample.TotalCount ||
		stored.Unit != sample.Unit || stored.ResourceID != sample.ResourceID {
		return gorm.ErrInvalidData
	}
	var rows []model.BPFHistogramBucket
	if err := tx.Select("le", "count").
		Where("sample_id = ? AND agent_id = ? AND kind = ?", stored.ID, sample.AgentID, sample.Kind).
		Limit(len(expected) + 1).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) != len(expected) {
		return gorm.ErrInvalidData
	}
	counts := make(map[float64]uint64, len(expected))
	for _, bucket := range expected {
		counts[bucket.LE] = bucket.Count
	}
	for _, row := range rows {
		count, ok := counts[row.LE]
		if !ok || row.Count != count {
			return gorm.ErrInvalidData
		}
		delete(counts, row.LE)
	}
	return nil
}

// HistogramPart includes the parent even when it has no bucket rows. Missing
// buckets from an interrupted older writer must not turn into a healthy slice.
type HistogramPart struct {
	SampleID    uint64
	AgentID     uint64
	ObservedAt  time.Time
	Unit        string
	BucketCount int
	TotalCount  uint64
	BucketID    uint64
	LE          float64
	Count       uint64
}

// WalkHistogramParts streams one bounded page at a time, in sample order.
// A single large sample may span multiple pages. BucketID 0 means no match.
func (r *BPFTelemetryRepository) WalkHistogramParts(ctx context.Context, f HistogramFilter, visit func(HistogramPart)) error {
	const pageSize = 20000
	samples := applyHistogramFilter(r.db.WithContext(ctx).Model(&model.BPFHistogramSample{}), f).
		Select("id,agent_id,kind,unit,observed_at,bucket_count,total_count")
	var last HistogramPart
	for {
		q := r.db.WithContext(ctx).Table("(?) AS s", samples).
			Select("s.id AS sample_id, s.agent_id, s.observed_at, s.unit, s.bucket_count, s.total_count, " +
				"COALESCE(b.id,0) AS bucket_id, COALESCE(b.le,0) AS le, COALESCE(b.count,0) AS count").
			Joins("LEFT JOIN bpf_histogram_buckets AS b ON b.sample_id = s.id AND b.agent_id = s.agent_id AND b.kind = s.kind")
		if last.SampleID != 0 {
			q = q.Where("(s.id < ? OR (s.id = ? AND b.id > ?))", last.SampleID, last.SampleID, last.BucketID)
		}
		var parts []HistogramPart
		if err := q.Order("s.id DESC, b.id ASC").Limit(pageSize).Scan(&parts).Error; err != nil {
			return err
		}
		for _, part := range parts {
			visit(part)
		}
		if len(parts) < pageSize {
			return nil
		}
		last = parts[len(parts)-1]
	}
}
