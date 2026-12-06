package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

type StorageNodeRepository struct{ db *gorm.DB }

func NewStorageNodeRepository() *StorageNodeRepository {
	return &StorageNodeRepository{db: db.GetDB()}
}
func (r *StorageNodeRepository) Create(ctx context.Context, node *model.RepositoryStorageNode) error {
	return r.db.WithContext(ctx).Create(node).Error
}
func (r *StorageNodeRepository) Get(ctx context.Context, id uint64) (*model.RepositoryStorageNode, error) {
	var node model.RepositoryStorageNode
	if err := r.db.WithContext(ctx).First(&node, id).Error; err != nil {
		return nil, err
	}
	return &node, nil
}
func (r *StorageNodeRepository) List(ctx context.Context, projectID uint64) ([]*model.RepositoryStorageNode, error) {
	var rows []*model.RepositoryStorageNode
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id ASC").Find(&rows).Error
	return rows, err
}
func (r *StorageNodeRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryStorageNode{}).Where("id = ?", id).Updates(fields).Error
}
func (r *StorageNodeRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.RepositoryStorageNode{}, id).Error
}

type PreflightRepository struct{ db *gorm.DB }

func NewPreflightRepository() *PreflightRepository { return &PreflightRepository{db: db.GetDB()} }
func (r *PreflightRepository) Create(ctx context.Context, row *model.RepositoryPreflightRecord) error {
	return r.db.WithContext(ctx).Create(row).Error
}
func (r *PreflightRepository) List(ctx context.Context, repositoryID uint64) ([]*model.RepositoryPreflightRecord, error) {
	var rows []*model.RepositoryPreflightRecord
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Order("id DESC").Limit(100).Find(&rows).Error
	return rows, err
}

type EnrollmentRepository struct{ db *gorm.DB }

func NewEnrollmentRepository() *EnrollmentRepository { return &EnrollmentRepository{db: db.GetDB()} }
func (r *EnrollmentRepository) Create(ctx context.Context, row *model.RepositoryNodeEnrollment) error {
	return r.db.WithContext(ctx).Create(row).Error
}
func (r *EnrollmentRepository) List(ctx context.Context, repositoryID uint64) ([]*model.RepositoryNodeEnrollment, error) {
	var rows []*model.RepositoryNodeEnrollment
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Order("id DESC").Limit(100).Find(&rows).Error
	return rows, err
}

type InstallSourceRepository struct{ db *gorm.DB }

func NewInstallSourceRepository() *InstallSourceRepository {
	return &InstallSourceRepository{db: db.GetDB()}
}
func (r *InstallSourceRepository) Create(ctx context.Context, row *model.RepositoryInstallSource) error {
	return r.db.WithContext(ctx).Create(row).Error
}
func (r *InstallSourceRepository) List(ctx context.Context, repositoryID uint64) ([]*model.RepositoryInstallSource, error) {
	var rows []*model.RepositoryInstallSource
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Order("id ASC").Find(&rows).Error
	return rows, err
}
func (r *InstallSourceRepository) Delete(ctx context.Context, id, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("id = ? AND repository_id = ?", id, repositoryID).
		Delete(&model.RepositoryInstallSource{}).Error
}

type AllowlistRepository struct{ db *gorm.DB }

func NewAllowlistRepository() *AllowlistRepository { return &AllowlistRepository{db: db.GetDB()} }
func (r *AllowlistRepository) Create(ctx context.Context, row *model.RepositoryRegistrationAllowlist) error {
	return r.db.WithContext(ctx).Create(row).Error
}
func (r *AllowlistRepository) List(ctx context.Context, projectID uint64) ([]*model.RepositoryRegistrationAllowlist, error) {
	var rows []*model.RepositoryRegistrationAllowlist
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id ASC").Find(&rows).Error
	return rows, err
}
func (r *AllowlistRepository) ListAll(ctx context.Context) ([]*model.RepositoryRegistrationAllowlist, error) {
	var rows []*model.RepositoryRegistrationAllowlist
	err := r.db.WithContext(ctx).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *AllowlistRepository) Delete(ctx context.Context, id, projectID uint64) error {
	return r.db.WithContext(ctx).Where("id = ? AND project_id = ?", id, projectID).
		Delete(&model.RepositoryRegistrationAllowlist{}).Error
}
