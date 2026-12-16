package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RelayNodeRepository 中继节点配置（r31）的持久化访问。
type RelayNodeRepository struct {
	db *gorm.DB
}

func NewRelayNodeRepository() *RelayNodeRepository {
	return &RelayNodeRepository{db: db.GetDB()}
}

func (r *RelayNodeRepository) Create(ctx context.Context, row *model.RelayNode) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *RelayNodeRepository) GetByID(ctx context.Context, id uint64) (*model.RelayNode, error) {
	var row model.RelayNode
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *RelayNodeRepository) GetByNodeID(ctx context.Context, nodeID string) (*model.RelayNode, error) {
	var row model.RelayNode
	if err := r.db.WithContext(ctx).Where("node_id = ?", nodeID).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *RelayNodeRepository) GetByAgentID(ctx context.Context, agentID uint64) (*model.RelayNode, error) {
	var row model.RelayNode
	if err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ListByProject 列出项目内全部中继节点（按 node_id 排序便于展示层级）。
func (r *RelayNodeRepository) ListByProject(ctx context.Context, projectID uint64) ([]*model.RelayNode, error) {
	var rows []*model.RelayNode
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).
		Order("node_id ASC, id ASC").Find(&rows).Error
	return rows, err
}

func (r *RelayNodeRepository) Save(ctx context.Context, row *model.RelayNode) error {
	return r.db.WithContext(ctx).Save(row).Error
}

func (r *RelayNodeRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.RelayNode{}, id).Error
}
