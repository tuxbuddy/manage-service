package dao

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// BPFTelemetryRepository bpf-event/v1 直方图与内核事件的持久化（issue #8）。
// 关系库是降级查询面与元数据层：ClickHouse 未启用时主链路完全可用。
type BPFTelemetryRepository struct {
	db *gorm.DB
}

func NewBPFTelemetryRepository() *BPFTelemetryRepository {
	return &BPFTelemetryRepository{db: db.GetDB()}
}

// InsertHistogramSample 幂等写入直方图摘要行；返回是否新插入（false=重复）。
func (r *BPFTelemetryRepository) InsertHistogramSample(ctx context.Context,
	row *model.BPFHistogramSample,
) (bool, error) {
	if row == nil {
		return false, nil
	}
	res := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "event_id"}}, DoNothing: true}).
		Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// InsertHistogramBatches 批量写入逐桶展开行。
func (r *BPFTelemetryRepository) InsertHistogramBatches(ctx context.Context,
	rows []*model.BPFHistogramBucket,
) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(rows, 500).Error
}

// InsertKernelEvent 幂等写入内核事件；返回是否新插入（false=重复事件）。
func (r *BPFTelemetryRepository) InsertKernelEvent(ctx context.Context,
	row *model.BPFKernelEvent,
) (bool, error) {
	if row == nil {
		return false, nil
	}
	res := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "event_id"}}, DoNothing: true}).
		Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// HistogramFilter 直方图摘要查询条件（时间范围 + 标签维度）。
type HistogramFilter struct {
	AgentIDs   []uint64
	AgentID    uint64
	ResourceID string
	Kind       string
	Quality    string
	From       time.Time
	To         time.Time
	Limit      int
}

// ListHistograms 查询直方图摘要行（observed_at 倒序）。
func (r *BPFTelemetryRepository) ListHistograms(ctx context.Context, f HistogramFilter,
) ([]*model.BPFHistogramSample, error) {
	query := r.db.WithContext(ctx).Model(&model.BPFHistogramSample{})
	query = applyHistogramFilter(query, f)
	if f.Limit <= 0 || f.Limit > 2000 {
		f.Limit = 500
	}
	var rows []*model.BPFHistogramSample
	err := query.Order("observed_at DESC, id DESC").Limit(f.Limit).Find(&rows).Error
	return rows, err
}

// HistogramBucketsFilter 逐桶分布查询条件。
type HistogramBucketsFilter struct {
	AgentID    uint64
	AgentIDs   []uint64
	ResourceID string
	Kind       string
	Quality    string
	From       time.Time
	To         time.Time
	Limit      int
}

// ListHistogramBuckets 查询窗口内逐桶行（le 升序，供分位数/桶分布归并）。
func (r *BPFTelemetryRepository) ListHistogramBuckets(ctx context.Context, f HistogramBucketsFilter,
) ([]*model.BPFHistogramBucket, error) {
	query := r.db.WithContext(ctx).Model(&model.BPFHistogramBucket{})
	if len(f.AgentIDs) > 0 {
		query = query.Where("agent_id IN ?", f.AgentIDs)
	}
	if f.AgentID > 0 {
		query = query.Where("agent_id = ?", f.AgentID)
	}
	if f.ResourceID != "" {
		query = query.Where("resource_id = ?", f.ResourceID)
	}
	if f.Kind != "" {
		query = query.Where("kind = ?", f.Kind)
	}
	if f.Quality != "" {
		query = query.Where("quality = ?", f.Quality)
	}
	if !f.From.IsZero() {
		query = query.Where("observed_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		query = query.Where("observed_at <= ?", f.To)
	}
	if f.Limit <= 0 || f.Limit > 20000 {
		f.Limit = 5000
	}
	var rows []*model.BPFHistogramBucket
	err := query.Order("observed_at ASC, id ASC, le ASC").Limit(f.Limit).Find(&rows).Error
	return rows, err
}

func applyHistogramFilter(query *gorm.DB, f HistogramFilter) *gorm.DB {
	if len(f.AgentIDs) > 0 {
		query = query.Where("agent_id IN ?", f.AgentIDs)
	}
	if f.AgentID > 0 {
		query = query.Where("agent_id = ?", f.AgentID)
	}
	if f.ResourceID != "" {
		query = query.Where("resource_id = ?", f.ResourceID)
	}
	if f.Kind != "" {
		query = query.Where("kind = ?", f.Kind)
	}
	if f.Quality != "" {
		query = query.Where("quality = ?", f.Quality)
	}
	if !f.From.IsZero() {
		query = query.Where("observed_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		query = query.Where("observed_at <= ?", f.To)
	}
	return query
}

// EventFilter 内核事件查询条件。
type EventFilter struct {
	AgentIDs   []uint64
	AgentID    uint64
	ResourceID string
	Kind       string
	Severity   string
	Quality    string
	From       time.Time
	To         time.Time
	Limit      int
}

// ListKernelEvents 查询内核事件（observed_at 倒序）。
func (r *BPFTelemetryRepository) ListKernelEvents(ctx context.Context, f EventFilter,
) ([]*model.BPFKernelEvent, error) {
	query := r.db.WithContext(ctx).Model(&model.BPFKernelEvent{})
	if len(f.AgentIDs) > 0 {
		query = query.Where("agent_id IN ?", f.AgentIDs)
	}
	if f.AgentID > 0 {
		query = query.Where("agent_id = ?", f.AgentID)
	}
	if f.ResourceID != "" {
		query = query.Where("resource_id = ?", f.ResourceID)
	}
	if f.Kind != "" {
		query = query.Where("kind = ?", f.Kind)
	}
	if f.Severity != "" {
		query = query.Where("severity = ?", f.Severity)
	}
	if f.Quality != "" {
		query = query.Where("quality = ?", f.Quality)
	}
	if !f.From.IsZero() {
		query = query.Where("observed_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		query = query.Where("observed_at <= ?", f.To)
	}
	if f.Limit <= 0 || f.Limit > 2000 {
		f.Limit = 500
	}
	var rows []*model.BPFKernelEvent
	err := query.Order("observed_at DESC, id DESC").Limit(f.Limit).Find(&rows).Error
	return rows, err
}

// HistogramKinds 返回窗口内出现过的直方图 kind（含单位）。
func (r *BPFTelemetryRepository) HistogramKinds(ctx context.Context, agentIDs []uint64,
	from, to time.Time,
) ([]model.BPFHistogramSample, error) {
	query := r.db.WithContext(ctx).Model(&model.BPFHistogramSample{}).
		Select("DISTINCT kind, unit")
	if len(agentIDs) > 0 {
		query = query.Where("agent_id IN ?", agentIDs)
	}
	if !from.IsZero() {
		query = query.Where("observed_at >= ?", from)
	}
	if !to.IsZero() {
		query = query.Where("observed_at <= ?", to)
	}
	var rows []model.BPFHistogramSample
	err := query.Order("kind").Find(&rows).Error
	return rows, err
}

// DeleteHistogramsBefore / DeleteEventsBefore 保留期清理。
func (r *BPFTelemetryRepository) DeleteHistogramsBefore(ctx context.Context, cutoff time.Time,
) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("observed_at < ?", cutoff).
		Delete(&model.BPFHistogramSample{})
	return res.RowsAffected, res.Error
}

func (r *BPFTelemetryRepository) DeleteEventsBefore(ctx context.Context, cutoff time.Time,
) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("observed_at < ?", cutoff).
		Delete(&model.BPFKernelEvent{})
	return res.RowsAffected, res.Error
}

// DeleteOrphanHistogramBuckets 清理没有摘要行的桶（摘要按窗口先过期）。
func (r *BPFTelemetryRepository) DeleteOrphanHistogramBuckets(ctx context.Context) error {
	return r.db.WithContext(ctx).Exec(
		"DELETE FROM bpf_histogram_buckets WHERE sample_id NOT IN " +
			"(SELECT id FROM bpf_histogram_samples)").Error
}
