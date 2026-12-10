package dao

import (
	"context"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 按「存储节点」维度的只读查询：原版仓库节点页会在每个节点下展开
// 「仓库分发 / 空间检查 / 最近任务」三张子表，而现有 dao 都是按仓库
// （repository_id）查询的，所以这里补三个 by node 的查法。

// ListByNode 返回分发到该节点的仓库记录。
func (r *StorageDistributionRepository) ListByNode(ctx context.Context, nodeID uint64) (
	[]*model.RepositoryStorageDistribution, error,
) {
	var rows []*model.RepositoryStorageDistribution
	err := r.db.WithContext(ctx).Where("node_id = ?", nodeID).Order("updated_at DESC").Find(&rows).Error
	return rows, err
}

// ListByNode 返回该节点的空间检查（预检）记录，最新在前。
func (r *PreflightRepository) ListByNode(ctx context.Context, nodeID uint64, limit int) (
	[]*model.RepositoryPreflightRecord, error,
) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows []*model.RepositoryPreflightRecord
	err := r.db.WithContext(ctx).Where("node_id = ?", nodeID).
		Order("created_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListByNode 返回该节点最近的远程任务（控制台展示用）。
func (r *NodeTaskRepository) ListByNode(ctx context.Context, nodeID uint64, limit int) (
	[]*model.RepositoryNodeTask, error,
) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var rows []*model.RepositoryNodeTask
	err := r.db.WithContext(ctx).Where("node_id = ?", nodeID).
		Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}
