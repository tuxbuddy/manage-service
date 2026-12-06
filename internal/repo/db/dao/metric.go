package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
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
	err := query.Order("m.ts ASC").Limit(limit).Scan(&rows).Error
	return rows, err
}

// Names 返回项目内出现过的指标名。
func (r *MetricRepository) Names(ctx context.Context, projectID uint64) ([]string, error) {
	var names []string
	err := r.db.WithContext(ctx).Table("metric_samples AS m").
		Select("DISTINCT m.metric").
		Joins("JOIN agents AS a ON a.id = m.agent_id").
		Where("a.project_id = ?", projectID).
		Order("m.metric ASC").Pluck("m.metric", &names).Error
	return names, err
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
