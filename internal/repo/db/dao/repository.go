package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

// RepositoryRepository 软件仓库的持久化访问。
type RepositoryRepository struct {
	db *gorm.DB
}

func NewRepositoryRepository() *RepositoryRepository {
	return &RepositoryRepository{db: db.GetDB()}
}

func (r *RepositoryRepository) Create(ctx context.Context, repo *model.Repository) error {
	return r.db.WithContext(ctx).Create(repo).Error
}

func (r *RepositoryRepository) GetByID(ctx context.Context, id uint64) (*model.Repository, error) {
	var repo model.Repository
	if err := r.db.WithContext(ctx).First(&repo, id).Error; err != nil {
		return nil, err
	}
	return &repo, nil
}

// GetByMirrorPath 查询项目内指定镜像路径的仓库（用于唯一性预检）。
func (r *RepositoryRepository) GetByMirrorPath(ctx context.Context, projectID uint64, mirrorPath string) (*model.Repository, error) {
	var repo model.Repository
	if err := r.db.WithContext(ctx).
		Where("project_id = ? AND mirror_path = ?", projectID, mirrorPath).
		First(&repo).Error; err != nil {
		return nil, err
	}
	return &repo, nil
}

// ListByProject 分页查询项目下的仓库。
func (r *RepositoryRepository) ListByProject(ctx context.Context, projectID uint64, page, pageSize int,
	pkgFormat, keyword string) ([]*model.Repository, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Repository{}).Where("project_id = ?", projectID)
	if pkgFormat != "" {
		query = query.Where("package_format = ?", pkgFormat)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("name LIKE ? OR mirror_path LIKE ?", like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var repos []*model.Repository
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&repos).Error; err != nil {
		return nil, 0, err
	}
	return repos, total, nil
}

func (r *RepositoryRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Repository{}).Where("id = ?", id).Updates(fields).Error
}

// SourceCounts 批量统计仓库的上游源数量。
func (r *RepositoryRepository) SourceCounts(ctx context.Context, repositoryIDs []uint64) (map[uint64]int32, error) {
	type row struct {
		RepositoryID uint64
		Total        int32
	}
	counts := make(map[uint64]int32, len(repositoryIDs))
	if len(repositoryIDs) == 0 {
		return counts, nil
	}
	var rows []row
	if err := r.db.WithContext(ctx).Model(&model.UpstreamSource{}).
		Select("repository_id, COUNT(*) AS total").
		Where("repository_id IN ?", repositoryIDs).
		Group("repository_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, item := range rows {
		counts[item.RepositoryID] = item.Total
	}
	return counts, nil
}

// SourceRepository 上游源的持久化访问。
type SourceRepository struct {
	db *gorm.DB
}

func NewSourceRepository() *SourceRepository {
	return &SourceRepository{db: db.GetDB()}
}

func (r *SourceRepository) Create(ctx context.Context, source *model.UpstreamSource) error {
	return r.db.WithContext(ctx).Create(source).Error
}

func (r *SourceRepository) ListByRepository(ctx context.Context, repositoryID uint64) ([]*model.UpstreamSource, error) {
	var sources []*model.UpstreamSource
	if err := r.db.WithContext(ctx).
		Where("repository_id = ?", repositoryID).
		Order("id ASC").
		Find(&sources).Error; err != nil {
		return nil, err
	}
	return sources, nil
}

// TaskRepository 仓库任务记录的持久化访问。
type TaskRepository struct {
	db *gorm.DB
}

func NewTaskRepository() *TaskRepository {
	return &TaskRepository{db: db.GetDB()}
}

func (r *TaskRepository) Create(ctx context.Context, task *model.RepositoryTask) error {
	return r.db.WithContext(ctx).Create(task).Error
}

func (r *TaskRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryTask{}).Where("id = ?", id).Updates(fields).Error
}

func (r *TaskRepository) GetByID(ctx context.Context, id uint64) (*model.RepositoryTask, error) {
	var task model.RepositoryTask
	if err := r.db.WithContext(ctx).First(&task, id).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

func (r *TaskRepository) ListByRepository(ctx context.Context, repositoryID uint64, page, pageSize int) ([]*model.RepositoryTask, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.RepositoryTask{}).Where("repository_id = ?", repositoryID)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var tasks []*model.RepositoryTask
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&tasks).Error; err != nil {
		return nil, 0, err
	}
	return tasks, total, nil
}

// PackageRepository 包索引的持久化访问。
type PackageRepository struct {
	db *gorm.DB
}

func NewPackageRepository() *PackageRepository {
	return &PackageRepository{db: db.GetDB()}
}

// Replace 用一次同步结果整体替换某仓库的包索引（事务内删除后分批写入）。
func (r *PackageRepository) Replace(ctx context.Context, repositoryID uint64, pkgs []*model.RepositoryPackage) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("repository_id = ?", repositoryID).Delete(&model.RepositoryPackage{}).Error; err != nil {
			return err
		}
		if len(pkgs) == 0 {
			return nil
		}
		return tx.CreateInBatches(pkgs, 200).Error
	})
}

func (r *PackageRepository) List(ctx context.Context, repositoryID uint64, page, pageSize int,
	keyword string) ([]*model.RepositoryPackage, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.RepositoryPackage{}).Where("repository_id = ?", repositoryID)
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("name LIKE ? OR summary LIKE ?", like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var pkgs []*model.RepositoryPackage
	if err := query.Order("name ASC, version ASC, release ASC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&pkgs).Error; err != nil {
		return nil, 0, err
	}
	return pkgs, total, nil
}
