package dao

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// K8sResourceRepository K8s 元数据资源行（manage-service#40）：按 agent
// 替换语义写入 + 跨 agent 范围读取（项目可见性经 agents 表 join 裁决，
// 项目变更即时生效，不落冗余 project_id）。
type K8sResourceRepository struct {
	db *gorm.DB
}

func NewK8sResourceRepository() *K8sResourceRepository {
	return &K8sResourceRepository{db: db.GetDB()}
}

// ReplaceByAgent 替换某 agent 的全部 K8s 资源行（快照全量替换语义：
// 删旧行 + 插新行，单事务；容器消亡即从清单消失）。
func (r *K8sResourceRepository) ReplaceByAgent(ctx context.Context,
	agentID uint64, rows []*model.K8sResource,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("agent_id = ?", agentID).
			Delete(&model.K8sResource{}).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		// resource_id 是全局唯一稳定身份。旧注册删除后可能留下指向已删 agent 的
		// 孤儿行（或同主机重新注册后旧 agent 尚未清理），仅按 agent_id 删除仍会
		// 撞唯一键；按本次上报的 resource_id 清理后再写入，由当前上报者接管。
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			if row.ResourceID != "" {
				ids = append(ids, row.ResourceID)
			}
		}
		if len(ids) > 0 {
			if err := tx.Where("resource_id IN ?", ids).
				Delete(&model.K8sResource{}).Error; err != nil {
				return err
			}
		}
		return tx.Create(rows).Error
	})
}

// K8sResourceRow 是 join agents 后的读出行：资源行 + 主机归属（项目 /
// 集群 / 主机名 / IP / arch / os），Provider 归一化时填充 Resource 视图。
type K8sResourceRow struct {
	model.K8sResource
	ProjectID     uint64 `gorm:"column:project_id"`
	ClusterID     uint64 `gorm:"column:cluster_id"`
	AgentUUID     string `gorm:"column:agent_uuid"`
	AgentHostname string `gorm:"column:hostname"`
	AgentIP       string `gorm:"column:ip"`
	AgentArch     string `gorm:"column:arch"`
	AgentOS       string `gorm:"column:os_kernel"`
}

// k8sAgentColumns join 侧取用的 agent 列（显式列出避免与资源列重名：
// agents.status / agents.name 等绝不带出）。
const k8sAgentColumns = "k8s_resources.*, agents.project_id, agents.cluster_id, " +
	"agents.agent_uuid, agents.hostname, agents.ip, agents.arch, agents.os_kernel"

// k8sScopedSelect 项目可见性 join（空 projectIDs = 系统侧不限）。
func (r *K8sResourceRepository) k8sScopedSelect(projectIDs []uint64) *gorm.DB {
	query := r.db.Model(&model.K8sResource{}).
		Select(k8sAgentColumns).
		Joins("JOIN agents ON agents.id = k8s_resources.agent_id")
	if len(projectIDs) > 0 {
		query = query.Where("agents.project_id IN ?", projectIDs)
	}
	return query
}

// ListScoped 范围内资源行（kind 过滤可选；有界上限由调用方给）。
func (r *K8sResourceRepository) ListScoped(ctx context.Context,
	projectIDs []uint64, kind string, limit int,
) ([]*K8sResourceRow, error) {
	if limit <= 0 {
		limit = 5000
	}
	query := r.k8sScopedSelect(projectIDs)
	if kind != "" {
		query = query.Where("k8s_resources.kind = ?", kind)
	}
	var rows []*K8sResourceRow
	err := query.Order("k8s_resources.kind ASC, k8s_resources.resource_id ASC").
		Limit(limit).Find(&rows).Error
	return rows, err
}

// GetByResourceID 按稳定 resource_id 取单行（范围内；不存在返回 nil）。
func (r *K8sResourceRepository) GetByResourceID(ctx context.Context,
	resourceID string, projectIDs []uint64,
) (*K8sResourceRow, error) {
	query := r.k8sScopedSelect(projectIDs).
		Where("k8s_resources.resource_id = ?", resourceID)
	var row K8sResourceRow
	err := query.First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}
