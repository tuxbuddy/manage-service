package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

// ClusterRepository 集群持久化访问。
type ClusterRepository struct {
	db *gorm.DB
}

func NewClusterRepository() *ClusterRepository {
	return &ClusterRepository{db: db.GetDB()}
}

func (r *ClusterRepository) Create(ctx context.Context, cluster *model.Cluster) error {
	return r.db.WithContext(ctx).Create(cluster).Error
}

func (r *ClusterRepository) GetByID(ctx context.Context, id uint64) (*model.Cluster, error) {
	var cluster model.Cluster
	if err := r.db.WithContext(ctx).First(&cluster, id).Error; err != nil {
		return nil, err
	}
	return &cluster, nil
}

func (r *ClusterRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Cluster{}).Where("id = ?", id).Updates(fields).Error
}

func (r *ClusterRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.Cluster{}, id).Error
}

func (r *ClusterRepository) ListByProject(ctx context.Context, projectID uint64) ([]*model.Cluster, error) {
	var clusters []*model.Cluster
	if err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id ASC").Find(&clusters).Error; err != nil {
		return nil, err
	}
	return clusters, nil
}

func (r *ClusterRepository) ListByProjects(ctx context.Context, projectIDs []uint64) ([]*model.Cluster, error) {
	if len(projectIDs) == 0 {
		return []*model.Cluster{}, nil
	}
	var clusters []*model.Cluster
	if err := r.db.WithContext(ctx).Where("project_id IN ?", projectIDs).Order("id ASC").Find(&clusters).Error; err != nil {
		return nil, err
	}
	return clusters, nil
}

// CountByProject 返回项目下集群数。
func (r *ClusterRepository) CountByProject(ctx context.Context, projectID uint64) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.Cluster{}).Where("project_id = ?", projectID).Count(&total).Error
	return total, err
}
