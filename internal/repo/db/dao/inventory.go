package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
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

// ReplacePlugins 用一次插件快照替换单个节点的插件清单。
// 供 plugin_action 任务回传最新快照时使用，避免等待下一次全量 inventory 上报。
func (r *InventoryRepository) ReplacePlugins(ctx context.Context, agentID uint64,
	plugins []model.InstancePlugin,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("agent_id = ?", agentID).Delete(&model.InstancePlugin{}).Error; err != nil {
			return err
		}
		if len(plugins) == 0 {
			return nil
		}
		return tx.CreateInBatches(plugins, 500).Error
	})
}

// ListPluginsByAgents 批量取多个节点的插件清单，避免项目级聚合时的 N+1 查询。
func (r *InventoryRepository) ListPluginsByAgents(ctx context.Context,
	agentIDs []uint64,
) ([]*model.InstancePlugin, error) {
	if len(agentIDs) == 0 {
		return nil, nil
	}
	var rows []*model.InstancePlugin
	err := r.db.WithContext(ctx).Where("agent_id IN ?", agentIDs).
		Order("agent_id ASC, name ASC").Find(&rows).Error
	return rows, err
}

func (r *InventoryRepository) ListSystemArgs(ctx context.Context, agentID uint64) ([]*model.InstanceSystemArg, error) {
	var rows []*model.InstanceSystemArg
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("name ASC").Find(&rows).Error
	return rows, err
}
