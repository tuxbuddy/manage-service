package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// QuarantineRepository 仓库包隔离历史。
type QuarantineRepository struct {
	db *gorm.DB
}

func NewQuarantineRepository() *QuarantineRepository {
	return &QuarantineRepository{db: db.GetDB()}
}

func (r *QuarantineRepository) Create(ctx context.Context, row *model.RepositoryQuarantineRecord) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *QuarantineRepository) List(ctx context.Context, repositoryID uint64, limit int) ([]*model.RepositoryQuarantineRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var rows []*model.RepositoryQuarantineRecord
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).
		Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ReleaseLatest 把某包最近一条未解除记录标记为已解除。
func (r *QuarantineRepository) ReleaseLatest(ctx context.Context, repositoryID, packageID uint64,
	operatorName string, at time.Time,
) error {
	var row model.RepositoryQuarantineRecord
	err := r.db.WithContext(ctx).Where("repository_id = ? AND package_id = ? AND released_at IS NULL",
		repositoryID, packageID).Order("id DESC").First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil
		}
		return err
	}
	return r.db.WithContext(ctx).Model(&row).Updates(map[string]any{
		"released_at": at, "release_operator_name": operatorName,
	}).Error
}
