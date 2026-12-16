package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RelayACLRuleRepository 中继 ACL 规则（manage-service#82）持久化访问。
type RelayACLRuleRepository struct {
	db *gorm.DB
}

func NewRelayACLRuleRepository() *RelayACLRuleRepository {
	return &RelayACLRuleRepository{db: db.GetDB()}
}

func (r *RelayACLRuleRepository) Create(ctx context.Context, row *model.RelayACLRule) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *RelayACLRuleRepository) GetByID(ctx context.Context, id uint64) (*model.RelayACLRule, error) {
	var row model.RelayACLRule
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *RelayACLRuleRepository) ListByProject(ctx context.Context, projectID uint64) ([]*model.RelayACLRule, error) {
	var rows []*model.RelayACLRule
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *RelayACLRuleRepository) Save(ctx context.Context, row *model.RelayACLRule) error {
	return r.db.WithContext(ctx).Save(row).Error
}

func (r *RelayACLRuleRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.RelayACLRule{}, id).Error
}
