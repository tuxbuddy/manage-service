package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RepositoryAIRepository 仓库 AI 分析历史。
type RepositoryAIRepository struct{ db *gorm.DB }

func NewRepositoryAIRepository() *RepositoryAIRepository {
	return &RepositoryAIRepository{db: db.GetDB()}
}

// DeleteByRepository 清理某个仓库的全部分析历史。
// 仓库删除必须级联，否则每条分析记录（含问题与回答全文）会永久留在库里成为孤儿。
func (r *RepositoryAIRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).
		Delete(&model.RepositoryAIAnalysis{}).Error
}

func (r *RepositoryAIRepository) Create(ctx context.Context, row *model.RepositoryAIAnalysis) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *RepositoryAIRepository) Get(ctx context.Context, id uint64) (*model.RepositoryAIAnalysis, error) {
	var row model.RepositoryAIAnalysis
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *RepositoryAIRepository) List(ctx context.Context, repositoryID uint64) ([]*model.RepositoryAIAnalysis, error) {
	var rows []*model.RepositoryAIAnalysis
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).
		Order("id DESC").Limit(100).Find(&rows).Error
	return rows, err
}

func (r *RepositoryAIRepository) Feedback(ctx context.Context, id uint64, feedback string, rating int) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryAIAnalysis{}).Where("id = ?", id).
		Updates(map[string]any{"feedback": feedback, "rating": rating}).Error
}
