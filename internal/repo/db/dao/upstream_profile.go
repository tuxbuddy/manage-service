package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type UpstreamProfileRepository struct{ db *gorm.DB }

func NewUpstreamProfileRepository() *UpstreamProfileRepository {
	return &UpstreamProfileRepository{db: db.GetDB()}
}

func (r *UpstreamProfileRepository) Create(ctx context.Context, profile *model.RepositoryUpstreamProfile) error {
	return r.db.WithContext(ctx).Create(profile).Error
}
func (r *UpstreamProfileRepository) Get(ctx context.Context, id uint64) (*model.RepositoryUpstreamProfile, error) {
	var row model.RepositoryUpstreamProfile
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}
func (r *UpstreamProfileRepository) List(ctx context.Context, projectID uint64) ([]*model.RepositoryUpstreamProfile, error) {
	var rows []*model.RepositoryUpstreamProfile
	// 项目列表 = 本项目模板 + 平台内置模板（project 0）；内置排前面便于界面固定展示。
	err := r.db.WithContext(ctx).
		Where("project_id IN ?", []uint64{projectID, 0}).
		Order("builtin DESC, id ASC").Find(&rows).Error
	return rows, err
}
func (r *UpstreamProfileRepository) FindByProjectAndName(ctx context.Context, projectID uint64, name string) (
	*model.RepositoryUpstreamProfile, error,
) {
	var row model.RepositoryUpstreamProfile
	err := r.db.WithContext(ctx).
		Where("project_id = ? AND name = ?", projectID, name).First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}
func (r *UpstreamProfileRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryUpstreamProfile{}).Where("id = ?", id).Updates(fields).Error
}
func (r *UpstreamProfileRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.RepositoryUpstreamProfile{}, id).Error
}
