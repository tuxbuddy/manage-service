package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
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

func (r *AgentRepository) GetByUUID(ctx context.Context, agentUUID string) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).Where("agent_uuid = ?", agentUUID).First(&agent).Error; err != nil {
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

// List 分页查询；status 精确过滤，keyword 模糊匹配主机名 / IP / MAC。
func (r *AgentRepository) List(ctx context.Context, page, pageSize int, status, keyword string) ([]*model.Agent, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Agent{})
	if status != "" {
		query = query.Where("status = ?", status)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("hostname LIKE ? OR ip LIKE ? OR mac LIKE ?", like, like, like)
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
