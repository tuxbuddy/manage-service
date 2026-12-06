package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

type InstanceIPRepository struct{ db *gorm.DB }

func NewInstanceIPRepository() *InstanceIPRepository { return &InstanceIPRepository{db: db.GetDB()} }

func (r *InstanceIPRepository) Create(ctx context.Context, row *model.InstanceIPMapping) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *InstanceIPRepository) List(ctx context.Context, agentID uint64) ([]*model.InstanceIPMapping, error) {
	var rows []*model.InstanceIPMapping
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *InstanceIPRepository) Delete(ctx context.Context, id, agentID uint64) error {
	return r.db.WithContext(ctx).Where("id = ? AND agent_id = ?", id, agentID).
		Delete(&model.InstanceIPMapping{}).Error
}
