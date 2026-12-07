package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// MetricMetaRepository 指标中文名/单位/tag 配置。
type MetricMetaRepository struct{ db *gorm.DB }

func NewMetricMetaRepository() *MetricMetaRepository {
	return &MetricMetaRepository{db: db.GetDB()}
}

func (r *MetricMetaRepository) List(ctx context.Context, metric string) ([]*model.MetricDescription, error) {
	query := r.db.WithContext(ctx)
	if metric != "" {
		query = query.Where("metrics_name = ?", metric)
	}
	var rows []*model.MetricDescription
	err := query.Order("group_name ASC, metrics_name ASC").Limit(2000).Find(&rows).Error
	return rows, err
}

func (r *MetricMetaRepository) Save(ctx context.Context, row *model.MetricDescription) error {
	return r.db.WithContext(ctx).Where("plugin_name = ? AND metrics_name = ?",
		row.PluginName, row.MetricsName).
		Assign(map[string]any{
			"group_name": row.GroupName, "group_ch_name": row.GroupChName,
			"metrics_ch_name": row.MetricsChName, "unit": row.Unit,
			"description": row.Description, "updated_at": row.UpdatedAt,
		}).FirstOrCreate(row).Error
}

func (r *MetricMetaRepository) ListTags(ctx context.Context, metric string) ([]*model.MetricTagInfo, error) {
	query := r.db.WithContext(ctx)
	if metric != "" {
		query = query.Where("metrics_name = ?", metric)
	}
	var rows []*model.MetricTagInfo
	err := query.Order("metrics_name ASC").Limit(2000).Find(&rows).Error
	return rows, err
}
