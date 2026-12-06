package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

// InventoryRepository 节点软件包/补丁/插件/系统参数清单。
type InventoryRepository struct {
	db *gorm.DB
}

func NewInventoryRepository() *InventoryRepository {
	return &InventoryRepository{db: db.GetDB()}
}

// Replace 在一个事务内替换某节点的全部清单，避免上报中途留下半套数据。
func (r *InventoryRepository) Replace(ctx context.Context, agentID uint64,
	packages []model.InstancePackage, patches []model.InstancePatch,
	plugins []model.InstancePlugin, args []model.InstanceSystemArg,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, table := range []any{
			&model.InstancePackage{}, &model.InstancePatch{},
			&model.InstancePlugin{}, &model.InstanceSystemArg{},
		} {
			if err := tx.Where("agent_id = ?", agentID).Delete(table).Error; err != nil {
				return err
			}
		}
		if len(packages) > 0 {
			if err := tx.CreateInBatches(packages, 500).Error; err != nil {
				return err
			}
		}
		if len(patches) > 0 {
			if err := tx.CreateInBatches(patches, 500).Error; err != nil {
				return err
			}
		}
		if len(plugins) > 0 {
			if err := tx.CreateInBatches(plugins, 500).Error; err != nil {
				return err
			}
		}
		if len(args) > 0 {
			if err := tx.CreateInBatches(args, 500).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *InventoryRepository) ListPackages(ctx context.Context, agentID uint64, keyword string) ([]*model.InstancePackage, error) {
	query := r.db.WithContext(ctx).Where("agent_id = ?", agentID)
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("name LIKE ? OR version LIKE ?", like, like)
	}
	var rows []*model.InstancePackage
	err := query.Order("name ASC").Limit(10000).Find(&rows).Error
	return rows, err
}

func (r *InventoryRepository) ListPatches(ctx context.Context, agentID uint64) ([]*model.InstancePatch, error) {
	var rows []*model.InstancePatch
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("name ASC").Find(&rows).Error
	return rows, err
}

func (r *InventoryRepository) ListPlugins(ctx context.Context, agentID uint64) ([]*model.InstancePlugin, error) {
	var rows []*model.InstancePlugin
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("name ASC").Find(&rows).Error
	return rows, err
}

func (r *InventoryRepository) ListSystemArgs(ctx context.Context, agentID uint64) ([]*model.InstanceSystemArg, error) {
	var rows []*model.InstanceSystemArg
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("name ASC").Find(&rows).Error
	return rows, err
}
