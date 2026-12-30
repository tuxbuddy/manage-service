package dao

import (
	"errors"
	"sync"
	"time"

	"gorm.io/gorm"
)

// IncompleteWriteStatus counts detected relational inconsistencies on this
// process, not missing samples. One upload may contain multiple transactions.
// A failed projection after successful plugin storage is not a failed upload.
type IncompleteWriteStatus struct {
	Total        uint64     `json:"total"`
	Metrics      uint64     `json:"metric_batches_total"`
	Plugins      uint64     `json:"plugin_batches_total"`
	Receipts     uint64     `json:"receipts_total"`
	Histograms   uint64     `json:"histograms_total"`
	KernelEvents uint64     `json:"kernel_events_total"`
	LastDetected *time.Time `json:"last_detected_at,omitempty"`
}

var incompleteWrites struct {
	sync.Mutex
	stats IncompleteWriteStatus
}

func IncompleteWrites() IncompleteWriteStatus {
	incompleteWrites.Lock()
	defer incompleteWrites.Unlock()
	out := incompleteWrites.stats
	if out.LastDetected != nil {
		stamp := *out.LastDetected
		out.LastDetected = &stamp
	}
	return out
}

type writePart uint8

const (
	metricPart writePart = iota
	pluginPart
	receiptPart
	histogramPart
	kernelPart
)

var errIncompleteRows = errors.New("relational telemetry row count mismatch")

// ErrIncompleteBatchRolledBack is limited to a raw metric or plugin batch.
// It cannot authorize replay of a multi-event request or an external write.
var ErrIncompleteBatchRolledBack = errors.New("incomplete raw batch rolled back")

func incomplete(part writePart) error {
	incompleteWrites.Lock()
	defer incompleteWrites.Unlock()
	s := &incompleteWrites.stats
	switch part {
	case metricPart:
		s.Metrics++
	case pluginPart:
		s.Plugins++
	case receiptPart:
		s.Receipts++
	case histogramPart:
		s.Histograms++
	case kernelPart:
		s.KernelEvents++
	default:
		return gorm.ErrInvalidData
	}
	now := time.Now().UTC()
	s.LastDetected = &now
	s.Total++
	return errIncompleteRows
}

// Call before the transaction owner commits, including after the last chunk.
// Do not apply this rule to upserts which can legitimately skip unchanged rows.
func exactInsert(tx *gorm.DB, part writePart, rows any, count int) error {
	result := tx.CreateInBatches(rows, telemetryBatchSize)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != int64(count) {
		return incomplete(part)
	}
	return nil
}

// Histogram writers share their enclosing event transaction. Standalone
// callers also need the count check to run before commit.
func checkedHistogramWrite(g *gorm.DB, write func(*gorm.DB) error) error {
	if _, nested := g.Statement.ConnPool.(gorm.TxCommitter); nested {
		return write(g.Session(&gorm.Session{SkipDefaultTransaction: true}))
	}
	_, err := attemptWriteTransaction(g, write)
	return err
}

func rawBatchOutcome(safe bool, err error) (bool, error) {
	if safe && errors.Is(err, errIncompleteRows) {
		return true, errors.Join(ErrIncompleteBatchRolledBack, err)
	}
	return safe, err
}
