package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ReplaceAssets 在一个事务内替换某节点的主机资产四类（用户 / 网卡 / 磁盘 / PCI）。
// 与 Replace 分开，是为了不改动已有调用方与测试签名；四类相互独立，缺哪类就清空哪类。
func (r *InventoryRepository) ReplaceAssets(ctx context.Context, agentID uint64,
	users []model.InstanceUser, nics []model.InstanceNIC,
	disks []model.InstanceDisk, pci []model.InstancePCIDevice,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, table := range []any{
			&model.InstanceUser{}, &model.InstanceNIC{},
			&model.InstanceDisk{}, &model.InstancePCIDevice{},
		} {
			if err := tx.Where("agent_id = ?", agentID).Delete(table).Error; err != nil {
				return err
			}
		}
		for _, batch := range []any{users, nics, disks, pci} {
			switch rows := batch.(type) {
			case []model.InstanceUser:
				if len(rows) > 0 {
					if err := tx.CreateInBatches(rows, 500).Error; err != nil {
						return err
					}
				}
			case []model.InstanceNIC:
				if len(rows) > 0 {
					if err := tx.CreateInBatches(rows, 500).Error; err != nil {
						return err
					}
				}
			case []model.InstanceDisk:
				if len(rows) > 0 {
					if err := tx.CreateInBatches(rows, 500).Error; err != nil {
						return err
					}
				}
			case []model.InstancePCIDevice:
				if len(rows) > 0 {
					if err := tx.CreateInBatches(rows, 500).Error; err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

// ListUsers 返回节点账号资产。
func (r *InventoryRepository) ListUsers(ctx context.Context, agentID uint64) ([]*model.InstanceUser, error) {
	var rows []*model.InstanceUser
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("uid asc, name asc").Find(&rows).Error
	return rows, err
}

// ListNICs 返回节点网卡资产。
func (r *InventoryRepository) ListNICs(ctx context.Context, agentID uint64) ([]*model.InstanceNIC, error) {
	var rows []*model.InstanceNIC
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("name asc").Find(&rows).Error
	return rows, err
}

// ListDisks 返回节点挂载点资产。
func (r *InventoryRepository) ListDisks(ctx context.Context, agentID uint64) ([]*model.InstanceDisk, error) {
	var rows []*model.InstanceDisk
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("mount_point asc").Find(&rows).Error
	return rows, err
}

// ListPCI 返回节点 PCI 设备资产。
func (r *InventoryRepository) ListPCI(ctx context.Context, agentID uint64) ([]*model.InstancePCIDevice, error) {
	var rows []*model.InstancePCIDevice
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("slot asc").Find(&rows).Error
	return rows, err
}
