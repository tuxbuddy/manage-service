package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RepositoryStatsRepository 汇总仓库的包数量、内容大小、最近同步与发布版本，
// 供控制台列表展示（原版「软件包数量 / 当前内容大小 / 最近同步 / 当前发布版本」）。
type RepositoryStatsRepository struct {
	db *gorm.DB
}

func NewRepositoryStatsRepository() *RepositoryStatsRepository {
	return &RepositoryStatsRepository{db: db.GetDB()}
}

// PackageStat 单个仓库的包统计。
type PackageStat struct {
	RepositoryID uint64 `gorm:"column:repository_id"`
	PackageCount int64  `gorm:"column:package_count"`
	ContentBytes int64  `gorm:"column:content_bytes"`
}

// PackageStats 批量统计仓库包的个数与总大小。
func (r *RepositoryStatsRepository) PackageStats(ctx context.Context, repositoryIDs []uint64) (map[uint64]PackageStat, error) {
	if len(repositoryIDs) == 0 {
		return map[uint64]PackageStat{}, nil
	}
	var rows []PackageStat
	if err := r.db.WithContext(ctx).
		Model(&model.RepositoryPackage{}).
		Select("repository_id, COUNT(*) AS package_count, COALESCE(SUM(size), 0) AS content_bytes").
		Where("repository_id IN ?", repositoryIDs).
		Group("repository_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint64]PackageStat, len(rows))
	for _, row := range rows {
		out[row.RepositoryID] = row
	}
	return out, nil
}

// LastSync 返回每个仓库最近一次成功任务的时间。
func (r *RepositoryStatsRepository) LastSync(ctx context.Context, repositoryIDs []uint64) (map[uint64]time.Time, error) {
	if len(repositoryIDs) == 0 {
		return map[uint64]time.Time{}, nil
	}
	var rows []struct {
		RepositoryID uint64    `gorm:"column:repository_id"`
		LastFinished time.Time `gorm:"column:last_finished"`
	}
	query := r.db.WithContext(ctx).
		Model(&model.RepositoryTask{}).
		Select("repository_id, MAX(finished_at) AS last_finished").
		Where("repository_id IN ? AND status = ? AND finished_at IS NOT NULL", repositoryIDs, model.TaskStatusSuccess).
		Group("repository_id")
	if r.db.Name() == "sqlite" {
		// SQLite 的聚合结果会丢失 DATETIME 声明，驱动随后返回无法扫描进 time.Time 的字符串。
		// 用聚合子查询筛选原表中的时间列，保留驱动的时区和精度处理。
		query = r.db.WithContext(ctx).Model(&model.RepositoryTask{}).
			Select("DISTINCT repository_id, finished_at AS last_finished").
			Where("(repository_id, finished_at) IN (?)", query)
	}
	if err := query.Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint64]time.Time, len(rows))
	for _, row := range rows {
		out[row.RepositoryID] = row.LastFinished
	}
	return out, nil
}

// PublishedRevisions 返回每个仓库当前发布的版本号（取最新一条 published 记录）。
func (r *RepositoryStatsRepository) PublishedRevisions(ctx context.Context, repositoryIDs []uint64) (map[uint64]string, error) {
	if len(repositoryIDs) == 0 {
		return map[uint64]string{}, nil
	}
	var rows []struct {
		RepositoryID uint64 `gorm:"column:repository_id"`
		RevisionKey  string `gorm:"column:revision_key"`
	}
	// 子查询取每个仓库最大的 published 记录 id，避免引入窗口函数依赖。
	sub := r.db.Model(&model.RepositoryRevision{}).
		Select("MAX(id)").
		Where("repository_id IN ? AND status = ?", repositoryIDs, "published").
		Group("repository_id")
	if err := r.db.WithContext(ctx).
		Model(&model.RepositoryRevision{}).
		Select("repository_id, revision_key").
		Where("id IN (?)", sub).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint64]string, len(rows))
	for _, row := range rows {
		out[row.RepositoryID] = row.RevisionKey
	}
	return out, nil
}
