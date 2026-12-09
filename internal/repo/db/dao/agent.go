package dao

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AgentRepository 受管节点资产的持久化访问。
type AgentRepository struct {
	db *gorm.DB
}

func NewAgentRepository() *AgentRepository {
	return &AgentRepository{db: db.GetDB()}
}

func (r *AgentRepository) Create(ctx context.Context, agent *model.Agent) error {
	return r.db.WithContext(ctx).Create(agent).Error
}

func (r *AgentRepository) GetByID(ctx context.Context, id uint64) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).First(&agent, id).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

// GetByIDs 一次取回一批节点（PK IN 查询）；缺失的 id 不在返回值里。
// 运维/命令批量下发此前逐个 GetByID，500 节点 = 500 次 PK 查询。
func (r *AgentRepository) GetByIDs(ctx context.Context, ids []uint64) (map[uint64]*model.Agent, error) {
	out := make(map[uint64]*model.Agent, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var agents []*model.Agent
	if err := r.db.WithContext(ctx).Where("id IN ?", ids).Find(&agents).Error; err != nil {
		return nil, err
	}
	for _, agent := range agents {
		out[agent.ID] = agent
	}
	return out, nil
}

func (r *AgentRepository) GetByUUID(ctx context.Context, agentUUID string) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).Where("agent_uuid = ?", agentUUID).First(&agent).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

func (r *AgentRepository) GetByIP(ctx context.Context, ip string) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).Where("ip = ?", ip).First(&agent).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

func (r *AgentRepository) GetByMAC(ctx context.Context, mac string) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).Where("mac = ?", mac).First(&agent).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

// UpdateRegistration 刷新注册信息与最后心跳时间。
func (r *AgentRepository) UpdateRegistration(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Agent{}).Where("id = ?", id).Updates(fields).Error
}

// Touch 刷新最后心跳时间与 agent 版本。
func (r *AgentRepository) Touch(ctx context.Context, id uint64, seenAt time.Time, agentVersion string) error {
	fields := map[string]any{"last_seen_at": seenAt}
	if agentVersion != "" {
		fields["agent_version"] = agentVersion
	}
	return r.db.WithContext(ctx).Model(&model.Agent{}).Where("id = ?", id).Updates(fields).Error
}

func (r *AgentRepository) UpdateStatus(ctx context.Context, id uint64, status string) error {
	return r.db.WithContext(ctx).Model(&model.Agent{}).Where("id = ?", id).Update("status", status).Error
}

// UpdateFields 更新可变字段（归属、负责人、资产信息等）。
func (r *AgentRepository) UpdateFields(ctx context.Context, id uint64, fields map[string]any) error {
	if len(fields) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.Agent{}).Where("id = ?", id).Updates(fields).Error
}

// Delete 删除节点资产记录。
//
// 只删 agents 行会留下节点侧的孤儿数据：IP 映射、软件包/补丁/插件清单、节点证书
// 仍指向已不存在的节点；主键复用时新节点还会凭空继承这些记录。
// 操作历史类数据（命令执行记录、运维任务目标、指标采样）属于留痕，保留不删。
func (r *AgentRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, row := range []any{
			&model.InstanceIPMapping{},
			&model.InstancePackage{},
			&model.InstancePatch{},
			&model.InstancePlugin{},
			&model.InstanceSystemArg{},
			&model.InstancePluginData{},
			&model.AgentCertificate{},
		} {
			if err := tx.Where("agent_id = ?", id).Delete(row).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&model.Agent{}, id).Error
	})
}

// ListByProject 返回项目下全部节点（导出用）。
func (r *AgentRepository) ListByProject(ctx context.Context, projectID uint64) ([]*model.Agent, error) {
	var agents []*model.Agent
	if err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id ASC").Find(&agents).Error; err != nil {
		return nil, err
	}
	return agents, nil
}

// CountByProject 统计项目下节点数（含未分配时 projectID=0）。
func (r *AgentRepository) CountByProject(ctx context.Context, projectID uint64) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.Agent{}).Where("project_id = ?", projectID).Count(&total).Error
	return total, err
}

// CountByStatus 统计项目内各准入状态数量。
func (r *AgentRepository) CountByStatus(ctx context.Context, projectID uint64) (map[string]int64, error) {
	type row struct {
		Status string
		Total  int64
	}
	var rows []row
	query := r.db.WithContext(ctx).Model(&model.Agent{}).Select("status, COUNT(*) AS total").Group("status")
	if projectID > 0 {
		query = query.Where("project_id = ?", projectID)
	}
	if err := query.Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, item := range rows {
		out[item.Status] = item.Total
	}
	return out, nil
}

// CountByCluster 统计项目内各集群的节点数（cluster_id=0 表示未分组）。
// 集群视图此前对每个集群重新 ListByProject 全量拉取后在内存里数数，
// C 个集群 = C 次全表；一条 GROUP BY 即可。
func (r *AgentRepository) CountByCluster(ctx context.Context, projectID uint64) (map[uint64]int64, error) {
	type row struct {
		ClusterID uint64
		Total     int64
	}
	var rows []row
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("cluster_id, COUNT(*) AS total").
		Where("project_id = ?", projectID).
		Group("cluster_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint64]int64, len(rows))
	for _, item := range rows {
		out[item.ClusterID] = item.Total
	}
	return out, nil
}

// List 分页查询；status 精确过滤，keyword 模糊匹配主机名 / IP / MAC。
func (r *AgentRepository) List(ctx context.Context, page, pageSize int, status, keyword string) ([]*model.Agent, int64, error) {
	return r.ListScoped(ctx, page, pageSize, status, keyword, nil, true, 0, "", "")
}

// ListScoped 按项目范围分页查询。
// all=true 表示超级管理员视角；projectIDs 为空且 all=false 时返回空集。
func (r *AgentRepository) ListScoped(ctx context.Context, page, pageSize int, status, keyword string,
	projectIDs []uint64, all bool, clusterID uint64, osName, osKernel string,
) ([]*model.Agent, int64, error) {
	if !all && len(projectIDs) == 0 {
		return []*model.Agent{}, 0, nil
	}
	query := r.db.WithContext(ctx).Model(&model.Agent{})
	if !all {
		query = query.Where("project_id IN ?", projectIDs)
	}
	if clusterID > 0 {
		query = query.Where("cluster_id = ?", clusterID)
	}
	if status != "" {
		query = query.Where("status = ?", status)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("hostname LIKE ? OR ip LIKE ? OR mac LIKE ? OR asset_id LIKE ? OR sn LIKE ?",
			like, like, like, like, like)
	}
	if osName = strings.TrimSpace(osName); osName != "" {
		query = query.Where("os_name LIKE ?", "%"+osName+"%")
	}
	if osKernel = strings.TrimSpace(osKernel); osKernel != "" {
		query = query.Where("os_kernel LIKE ?", "%"+osKernel+"%")
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var agents []*model.Agent
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&agents).Error; err != nil {
		return nil, 0, err
	}
	return agents, total, nil
}

// RegisterTokenRepository 一次性注册令牌的持久化访问。
type RegisterTokenRepository struct {
	db *gorm.DB
}

func NewRegisterTokenRepository() *RegisterTokenRepository {
	return &RegisterTokenRepository{db: db.GetDB()}
}

func (r *RegisterTokenRepository) Create(ctx context.Context, token *model.AgentRegisterToken) error {
	return r.db.WithContext(ctx).Create(token).Error
}

func (r *RegisterTokenRepository) GetByHash(ctx context.Context, hash string) (*model.AgentRegisterToken, error) {
	var token model.AgentRegisterToken
	if err := r.db.WithContext(ctx).Where("token_hash = ?", hash).First(&token).Error; err != nil {
		return nil, err
	}
	return &token, nil
}

// Consume 原子占用令牌：只有未使用过的令牌能成功一次。
func (r *RegisterTokenRepository) Consume(ctx context.Context, id uint64, usedAt time.Time) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.AgentRegisterToken{}).
		Where("id = ? AND used_at IS NULL", id).
		Update("used_at", usedAt)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

func (r *RegisterTokenRepository) BindAgent(ctx context.Context, id, agentID uint64) error {
	return r.db.WithContext(ctx).Model(&model.AgentRegisterToken{}).
		Where("id = ?", id).
		Update("used_by_agent_id", agentID).Error
}

func (r *RegisterTokenRepository) List(ctx context.Context, page, pageSize int) ([]*model.AgentRegisterToken, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.AgentRegisterToken{})
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var tokens []*model.AgentRegisterToken
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&tokens).Error; err != nil {
		return nil, 0, err
	}
	return tokens, total, nil
}

// DistinctValues 返回节点某列去重值，支持项目范围。
func (r *AgentRepository) DistinctValues(ctx context.Context, column string, projectIDs []uint64,
	all bool,
) ([]string, error) {
	switch column {
	case "os_name", "os_kernel", "os_family", "os_version_id":
	default:
		return nil, nil
	}
	query := r.db.WithContext(ctx).Model(&model.Agent{}).Distinct(column)
	if !all {
		if len(projectIDs) == 0 {
			return []string{}, nil
		}
		query = query.Where("project_id IN ?", projectIDs)
	}
	var values []string
	err := query.Where(column+" <> ''").Order(column).Pluck(column, &values).Error
	return values, err
}
