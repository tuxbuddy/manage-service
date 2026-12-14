package dao

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// MetricRepository 指标采样点。
type MetricRepository struct {
	db *gorm.DB
}

func NewMetricRepository() *MetricRepository {
	return &MetricRepository{db: db.GetDB()}
}

func (r *MetricRepository) Insert(ctx context.Context, samples []*model.MetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(samples, 500).Error
}

// Query 按项目/节点/指标/时间窗口查询原始采样点。
// limit 截断时保留窗口内最新的 limit 条（返回顺序仍为时间升序）：
// 监控页查询 3d/7d 这类宽窗口时，窗口内采样点数量远超上限，
// 若按时间升序截断只会取到最旧的一段，图表右侧（最近时段）会整段缺失。
func (r *MetricRepository) Query(ctx context.Context, projectID, agentID uint64, metric string,
	from, to time.Time, limit int,
) ([]*model.MetricSample, error) {
	query := r.db.WithContext(ctx).Table("metric_samples AS m").
		Select("m.*").
		Joins("JOIN agents AS a ON a.id = m.agent_id").
		Where("a.project_id = ?", projectID)
	if agentID > 0 {
		query = query.Where("m.agent_id = ?", agentID)
	}
	if metric != "" {
		query = query.Where("m.metric = ?", metric)
	}
	if !from.IsZero() {
		query = query.Where("m.ts >= ?", from)
	}
	if !to.IsZero() {
		query = query.Where("m.ts <= ?", to)
	}
	if limit <= 0 || limit > 10000 {
		limit = 2000
	}
	var rows []*model.MetricSample
	if err := query.Order("m.ts DESC").Limit(limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	// 反转回时间升序，保持对外的时间序契约。
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// QueryByAgents 按节点集合 / 指标 / 时间窗口查询原始采样点（告警评估引擎
// 内部面，issue #37）：与 Query 同序契约（时间升序，limit 截断保留最新）。
func (r *MetricRepository) QueryByAgents(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time, limit int,
) ([]*model.MetricSample, error) {
	if len(agentIDs) == 0 {
		return []*model.MetricSample{}, nil
	}
	query := r.db.WithContext(ctx).Table("metric_samples").
		Where("agent_id IN ?", agentIDs)
	if metric != "" {
		query = query.Where("metric = ?", metric)
	}
	if !from.IsZero() {
		query = query.Where("ts >= ?", from)
	}
	if !to.IsZero() {
		query = query.Where("ts <= ?", to)
	}
	if limit <= 0 || limit > 10000 {
		limit = 2000
	}
	var rows []*model.MetricSample
	if err := query.Order("ts DESC").Limit(limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// Names 返回项目内出现过的指标名。
//
// 已知慢路径（issue #68）：JOIN agents 全表扫 metric_samples 取 DISTINCT，
// 294 万行 3.7s。仅作为 metric_catalog 维度表为空时的兜底（见
// MetricRepository.NamesFromCatalog），正常请求不再走本方法。
func (r *MetricRepository) Names(ctx context.Context, projectID uint64) ([]string, error) {
	var names []string
	err := r.db.WithContext(ctx).Table("metric_samples AS m").
		Select("DISTINCT m.metric").
		Joins("JOIN agents AS a ON a.id = m.agent_id").
		Where("a.project_id = ?", projectID).
		Order("m.metric ASC").Pluck("m.metric", &names).Error
	return names, err
}

// NamesFromCatalog 从指标名维度表读取项目指标名（issue #68 快路径）。
// 唯一索引 uk_metric_catalog_project_metric(project_id, metric) 前缀点查：
// SEARCH metric_catalog USING INDEX（project_id=?），行数 = 项目指标基数，
// 且索引已按 metric 有序——免 DISTINCT、免临时 B-Tree 排序、零采样表扫描。
func (r *MetricRepository) NamesFromCatalog(ctx context.Context, projectID uint64) ([]string, error) {
	var names []string
	err := r.db.WithContext(ctx).Model(&model.MetricCatalog{}).
		Where("project_id = ?", projectID).
		Order("metric ASC").Pluck("metric", &names).Error
	return names, err
}

// EnsureCatalog 幂等登记 (project_id, metric) 维度行（Ingest 上报面调用）。
// 先查后插：稳态心跳批次里指标名都已登记，一次唯一索引读即短路、零写
// 放大；新指标首次出现才落写（ON CONFLICT 忽略，多副本并发上报安全）。
func (r *MetricRepository) EnsureCatalog(ctx context.Context, projectID uint64, metrics []string) error {
	if projectID == 0 || len(metrics) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(metrics))
	uniq := make([]string, 0, len(metrics))
	for _, metric := range metrics {
		metric = strings.TrimSpace(metric)
		if metric == "" {
			continue
		}
		if _, ok := seen[metric]; ok {
			continue
		}
		seen[metric] = struct{}{}
		uniq = append(uniq, metric)
	}
	if len(uniq) == 0 {
		return nil
	}
	var existing []string
	if err := r.db.WithContext(ctx).Model(&model.MetricCatalog{}).
		Where("project_id = ? AND metric IN ?", projectID, uniq).
		Pluck("metric", &existing).Error; err != nil {
		return err
	}
	registered := make(map[string]struct{}, len(existing))
	for _, metric := range existing {
		registered[metric] = struct{}{}
	}
	rows := make([]*model.MetricCatalog, 0, len(uniq))
	for _, metric := range uniq {
		if _, ok := registered[metric]; ok {
			continue
		}
		rows = append(rows, &model.MetricCatalog{ProjectID: projectID, Metric: metric})
	}
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(rows).Error
}

// Latest 返回某节点每个指标的最新值。
func (r *MetricRepository) Latest(ctx context.Context, agentID uint64) ([]*model.MetricSample, error) {
	var rows []*model.MetricSample
	err := r.db.WithContext(ctx).Raw(`
		SELECT m.* FROM metric_samples m
		JOIN (SELECT metric, MAX(ts) AS ts FROM metric_samples WHERE agent_id = ? GROUP BY metric) latest
		ON m.metric = latest.metric AND m.ts = latest.ts
		WHERE m.agent_id = ?`, agentID, agentID).Scan(&rows).Error
	return rows, err
}

// DeleteBefore 清理过期采样点。
func (r *MetricRepository) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Where("ts < ?", cutoff).Delete(&model.MetricSample{})
	return result.RowsAffected, result.Error
}

// MaxID 返回采样点表的最大自增 id（无行时为 0）；OTel 导出游标初始化用
// （issue #39：导出面只增量拉取启动后的新行，不回填历史）。
func (r *MetricRepository) MaxID(ctx context.Context) (uint64, error) {
	var id *uint64
	if err := r.db.WithContext(ctx).Model(&model.MetricSample{}).
		Select("MAX(id)").Scan(&id).Error; err != nil {
		return 0, err
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}

// ListAfterID 按自增 id 游标升序取新采样点（OTel 导出面增量拉取，
// issue #39）：`id > afterID`、limit 截断（缺省 1000，上限 10000）。
func (r *MetricRepository) ListAfterID(ctx context.Context, afterID uint64, limit int) ([]*model.MetricSample, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	var rows []*model.MetricSample
	err := r.db.WithContext(ctx).Where("id > ?", afterID).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}
