package dao

import (
	"context"
	"errors"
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
	return checkedHistogramWrite(r.db.WithContext(ctx), func(tx *gorm.DB) error {
		return exactInsert(tx, histogramPart, rows, len(rows))
	})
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
	if res.RowsAffected == 1 {
		return true, nil
	}
	if res.RowsAffected != 0 {
		return false, incomplete(kernelPart)
	}
	// ON CONFLICT DO NOTHING and an ignored INSERT both return zero.
	// Only a stored event with the same identity makes a replay successful.
	var found model.BPFKernelEvent
	err := r.db.WithContext(ctx).Select("event_id", "agent_id", "kind", "resource_id", "unit").
		Where("event_id = ? AND agent_id = ?", row.EventID, row.AgentID).Take(&found).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, incomplete(kernelPart)
	}
	if err != nil {
		return false, err
	}
	if found.EventID != row.EventID || found.Kind != row.Kind || found.ResourceID != row.ResourceID || found.Unit != row.Unit {
		return false, incomplete(kernelPart)
	}
	return false, nil
}

// RollupFilter rollup 层查询条件（时间范围 + 维度）。
type RollupFilter struct {
	// For a distribution, group the entire time range before limiting the output.
	ByAgentAndBound bool
	Granularity     string
	AgentIDs        []uint64
	AgentID         uint64
	ResourceID      string
	Kind            string
	From            time.Time
	To              time.Time
	Limit           int
}

// InsertRollups 写入 rollup 行；同一唯一键的 count 按累加合并（跨批次落到
// 同一时间桶时需要累加）。
func (r *BPFTelemetryRepository) InsertRollups(ctx context.Context,
	rows []*model.BPFHistogramRollup,
) error {
	if len(rows) == 0 {
		return nil
	}
	conflict := clause.OnConflict{
		Columns: []clause.Column{
			{Name: "granularity"}, {Name: "bucket_start"}, {Name: "agent_id"},
			{Name: "resource_id"}, {Name: "kind"}, {Name: "le"},
		},
		DoUpdates: clause.Assignments(map[string]any{
			"count":            gorm.Expr(rollupCountAddExpr(r.db.Name())),
			"terminated_total": gorm.Expr(rollupTerminatedAddExpr(r.db.Name())),
			"bucket_delta":     gorm.Expr(rollupDeltaAddExpr(r.db.Name())),
		}),
	}
	return checkedHistogramWrite(r.db.WithContext(ctx), func(tx *gorm.DB) error {
		result := tx.Clauses(conflict).CreateInBatches(rows, 200)
		if result.Error != nil {
			return result.Error
		}
		n := int64(len(rows))
		if tx.Name() == "mysql" {
			// ON DUPLICATE KEY UPDATE counts an insert as one, an addition
			// as two, and an unchanged all-zero contribution as zero. The
			// aggregate is a bound, not a per-key confirmation on MySQL.
			minimum := n
			for _, item := range rows {
				if item.Count == 0 && item.TerminatedTotal == 0 && item.BucketDelta == 0 {
					minimum--
				}
			}
			if result.RowsAffected < minimum || result.RowsAffected > 2*n {
				return incomplete(histogramPart)
			}
		} else if result.RowsAffected != n {
			return incomplete(histogramPart)
		}
		return nil
	})
}

func rollupDeltaAddExpr(dialect string) string {
	switch dialect {
	case "mysql":
		return "bucket_delta + VALUES(bucket_delta)"
	case "postgres":
		return `bpf_histogram_rollups."bucket_delta" + excluded."bucket_delta"`
	default:
		return "bucket_delta + excluded.bucket_delta"
	}
}

// rollupTerminatedAddExpr 返回「terminated_total + 新值」的 SQL 表达式
// （按方言拼装，语义同 rollupCountAddExpr）。
func rollupTerminatedAddExpr(dialect string) string {
	switch dialect {
	case "mysql":
		return "terminated_total + VALUES(terminated_total)"
	case "postgres":
		// PostgreSQL 的 ON CONFLICT DO UPDATE 中未限定目标表列名会与 excluded
		// 同名列产生歧义（SQLSTATE 42702），必须用目标表名限定引用。
		return `bpf_histogram_rollups."terminated_total" + excluded."terminated_total"`
	default:
		return "terminated_total + excluded.terminated_total"
	}
}

// rollupCountAddExpr 返回「count + 新值」的 SQL 表达式（按方言拼装）：
// MySQL 的 ON DUPLICATE KEY UPDATE 用 VALUES(col)，其余方言用 excluded.col。
// 表达式内不绑参数（bind 参数无法承载 excluded/VALUES 引用）。
func rollupCountAddExpr(dialect string) string {
	switch dialect {
	case "mysql":
		return "count + VALUES(count)"
	case "postgres":
		return `bpf_histogram_rollups."count" + excluded."count"`
	default:
		return "count + excluded.count"
	}
}

// ListRollupBuckets 查询 rollup 分布行与总量行，默认按 observed_at 升序。
func (r *BPFTelemetryRepository) ListRollupBuckets(ctx context.Context, f RollupFilter,
) ([]*model.BPFHistogramRollup, error) {
	q := r.db.WithContext(ctx).Model(&model.BPFHistogramRollup{}).
		Where("granularity = ?", f.Granularity)
	if len(f.AgentIDs) > 0 {
		q = q.Where("agent_id IN ?", f.AgentIDs)
	} else if f.AgentID > 0 {
		q = q.Where("agent_id = ?", f.AgentID)
	}
	if f.ResourceID != "" {
		q = q.Where("resource_id = ?", f.ResourceID)
	}
	if f.Kind != "" {
		q = q.Where("kind = ?", f.Kind)
	}
	if !f.From.IsZero() {
		q = q.Where("observed_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		q = q.Where("observed_at <= ?", f.To)
	}
	if f.Limit > 0 {
		q = q.Limit(f.Limit)
	}
	var rows []*model.BPFHistogramRollup
	if f.ByAgentAndBound {
		q = q.Select("agent_id,kind,le,SUM(count) AS count,SUM(terminated_total) AS terminated_total,SUM(bucket_delta) AS bucket_delta").
			Group("agent_id,kind,le").Order("kind, agent_id, le")
	} else {
		q = q.Order("observed_at ASC")
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// DeleteRollupsBefore 删除某粒度层中早于 cutoff 的 rollup 行（分层保留期）。
func (r *BPFTelemetryRepository) DeleteRollupsBefore(ctx context.Context, granularity string,
	cutoff time.Time,
) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("granularity = ? AND observed_at < ?", granularity, cutoff).
		Delete(&model.BPFHistogramRollup{})
	return res.RowsAffected, res.Error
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
	// PageByID reads from newest to oldest ID for complete evaluation windows.
	PageByID   bool
	BeforeID   uint64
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
		// Quality is stored on the parent sample, never on a bucket.
		query = query.Where("EXISTS (SELECT 1 FROM bpf_histogram_samples s WHERE s.id = bpf_histogram_buckets.sample_id AND s.quality = ?)", f.Quality)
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
	if f.PageByID {
		if f.BeforeID != 0 {
			query = query.Where("id < ?", f.BeforeID)
		}
		query = query.Order("id DESC")
	} else {
		query = query.Order("observed_at ASC, id ASC, le ASC")
	}
	err := query.Limit(f.Limit).Find(&rows).Error
	return rows, err
}

// ListHistogramBucketsBySamples 按摘要行取桶（issue #45）：分布与分母必须
// 来自同一批样本——摘要取「最新 N 个」，桶按这 N 个摘要的 sample_id 取，
// 否则两条查询各自截断（摘要 500 行倒序、桶 20000 行正序）会落到不同的样本
// 集合上，分母与分布不同源。
func (r *BPFTelemetryRepository) ListHistogramBucketsBySamples(ctx context.Context,
	sampleIDs []uint64, limit int,
) ([]*model.BPFHistogramBucket, error) {
	if len(sampleIDs) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 20000 {
		limit = 20000
	}
	var rows []*model.BPFHistogramBucket
	err := r.db.WithContext(ctx).Model(&model.BPFHistogramBucket{}).
		Where("sample_id IN ?", sampleIDs).
		Order("observed_at ASC, id ASC, le ASC").
		Limit(limit).Find(&rows).Error
	return rows, err
}

// CountHistogramsByKind 统计窗口内各 kind 的摘要行数（issue #45）：用于标注
// 「本次结果是窗口内的子集」（截断），不返回行本身。
func (r *BPFTelemetryRepository) CountHistogramsByKind(ctx context.Context,
	f HistogramFilter,
) (map[string]int, error) {
	query := r.db.WithContext(ctx).Model(&model.BPFHistogramSample{}).
		Select("kind, count(*) as cnt")
	query = applyHistogramFilter(query, f)
	var rows []struct {
		Kind string
		Cnt  int
	}
	if err := query.Group("kind").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, row := range rows {
		out[row.Kind] = row.Cnt
	}
	return out, nil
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
	PageByEventID    bool
	BeforeEventID    string
	BeforeObservedAt time.Time
	AgentIDs         []uint64
	AgentID          uint64
	ResourceID       string
	Kind             string
	Severity         string
	Quality          string
	From             time.Time
	To               time.Time
	Limit            int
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
	if f.PageByEventID {
		if f.BeforeEventID != "" {
			query = query.Where("(observed_at < ? OR (observed_at = ? AND event_id < ?))", f.BeforeObservedAt, f.BeforeObservedAt, f.BeforeEventID)
		}
		query = query.Order("observed_at DESC, event_id DESC")
	} else {
		query = query.Order("observed_at DESC, id DESC")
	}
	err := query.Limit(f.Limit).Find(&rows).Error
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

// DeleteHistogramsBefore 分批清理过期直方图摘要（#98）：每批先取 id，同一
// 事务里按 sample_id 删桶、按 id 删摘要——桶随摘要同批回收，不再依赖每小时
// 一次的 NOT IN 全表扫描。
func (r *BPFTelemetryRepository) DeleteHistogramsBefore(ctx context.Context, cutoff time.Time,
) (int64, error) {
	batch, _ := purgeBatchSettings()
	var total int64
	for {
		var ids []uint64
		if err := r.db.WithContext(ctx).Model(&model.BPFHistogramSample{}).
			Where("observed_at < ?", cutoff).Limit(batch).Pluck("id", &ids).Error; err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}
		if err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("sample_id IN ?", ids).Delete(&model.BPFHistogramBucket{}).Error; err != nil {
				return err
			}
			return tx.Where("id IN ?", ids).Delete(&model.BPFHistogramSample{}).Error
		}); err != nil {
			return total, err
		}
		total += int64(len(ids))
		if len(ids) < batch {
			return total, nil
		}
		if err := pauseBetween(ctx); err != nil {
			return total, err
		}
	}
}

// DeleteEventsBefore 分批清理过期内核事件（#98，单语句无界 DELETE 会长时间
// 持写锁）。
func (r *BPFTelemetryRepository) DeleteEventsBefore(ctx context.Context, cutoff time.Time,
) (int64, error) {
	return deleteBatched(ctx, r.db, "bpf_kernel_events", "id", "observed_at < ?", cutoff)
}

// DeleteOrphanHistogramBuckets 分批清理没有摘要行的孤儿桶（历史版本遗留：
// 当前 DeleteHistogramsBefore 已随摘要同批删桶，孤儿只减不增）。返回清理的
// 桶行数；调用方可用返回值判断是否还需要继续周期性清扫。
func (r *BPFTelemetryRepository) DeleteOrphanHistogramBuckets(ctx context.Context) (int64, error) {
	batch, _ := purgeBatchSettings()
	var total int64
	for {
		var ids []uint64
		if err := r.db.WithContext(ctx).Raw(
			"SELECT DISTINCT sample_id FROM bpf_histogram_buckets "+
				"WHERE sample_id NOT IN (SELECT id FROM bpf_histogram_samples) LIMIT ?",
			batch).Scan(&ids).Error; err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}
		res := r.db.WithContext(ctx).
			Where("sample_id IN ?", ids).
			Delete(&model.BPFHistogramBucket{})
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
		if err := pauseBetween(ctx); err != nil {
			return total, err
		}
	}
}

// MaxKernelEventID 返回内核事件表的最大自增 id（无行时为 0）；OTel 导出
// 游标初始化用（issue #39：只增量拉取启动后的新事件，不回填历史）。
func (r *BPFTelemetryRepository) MaxKernelEventID(ctx context.Context) (uint64, error) {
	var id *uint64
	if err := r.db.WithContext(ctx).Model(&model.BPFKernelEvent{}).
		Select("MAX(id)").Scan(&id).Error; err != nil {
		return 0, err
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}

// ListKernelEventsAfterID 按自增 id 游标升序取新内核事件（OTel 导出面
// 增量拉取，issue #39）：`id > afterID`、limit 截断（缺省 1000，上限 10000）。
func (r *BPFTelemetryRepository) ListKernelEventsAfterID(ctx context.Context,
	afterID uint64, limit int,
) ([]*model.BPFKernelEvent, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	var rows []*model.BPFKernelEvent
	err := r.db.WithContext(ctx).Where("id > ?", afterID).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}
