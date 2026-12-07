package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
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

// MarkStaleOffline 把心跳超时的远程节点标记为 offline；从未心跳的节点不受影响。
func (r *StorageNodeRepository) MarkStaleOffline(ctx context.Context, cutoff time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Model(&model.RepositoryStorageNode{}).
		Where("kind = ? AND status = ? AND last_heartbeat_at IS NOT NULL AND last_heartbeat_at < ?",
			"remote", "online", cutoff).
		Updates(map[string]any{"status": "offline", "message": "worker heartbeat timeout"})
	return result.RowsAffected, result.Error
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

func (r *EnrollmentRepository) GetByHash(ctx context.Context, tokenHash string) (*model.RepositoryNodeEnrollment, error) {
	var row model.RepositoryNodeEnrollment
	if err := r.db.WithContext(ctx).Where("token_hash = ?", tokenHash).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// Consume 原子标记 enrollment 已使用；已被使用/过期时返回 false。
func (r *EnrollmentRepository) Consume(ctx context.Context, id uint64, now time.Time) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.RepositoryNodeEnrollment{}).
		Where("id = ? AND used_at IS NULL AND expires_at > ?", id, now).
		Update("used_at", now)
	return result.RowsAffected == 1, result.Error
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
