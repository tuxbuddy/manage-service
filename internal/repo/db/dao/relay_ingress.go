package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RelayIngressConfigRepository 是内置中继入口配置的持久化访问。
type RelayIngressConfigRepository struct {
	db *gorm.DB
}

func NewRelayIngressConfigRepository() *RelayIngressConfigRepository {
	return &RelayIngressConfigRepository{db: db.GetDB()}
}

func (r *RelayIngressConfigRepository) GetByProject(ctx context.Context, projectID uint64) (*model.RelayIngressConfig, error) {
	var row model.RelayIngressConfig
	if err := r.db.WithContext(ctx).Where("project_id = ?", projectID).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *RelayIngressConfigRepository) ListAll(ctx context.Context) ([]*model.RelayIngressConfig, error) {
	var rows []*model.RelayIngressConfig
	err := r.db.WithContext(ctx).Order("project_id ASC").Find(&rows).Error
	return rows, err
}

func (r *RelayIngressConfigRepository) Create(ctx context.Context, row *model.RelayIngressConfig) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *RelayIngressConfigRepository) Save(ctx context.Context, row *model.RelayIngressConfig) error {
	return r.db.WithContext(ctx).Save(row).Error
}

// DeleteByProject 删除项目的内置入口配置（热生效失败回滚新建配置时使用）。
func (r *RelayIngressConfigRepository) DeleteByProject(ctx context.Context, projectID uint64) error {
	return r.db.WithContext(ctx).Where("project_id = ?", projectID).Delete(&model.RelayIngressConfig{}).Error
}
