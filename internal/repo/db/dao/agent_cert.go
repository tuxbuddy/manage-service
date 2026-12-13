package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AgentCertificateRepository 记录/吊销 agent 客户端证书。
type AgentCertificateRepository struct {
	db *gorm.DB
}

func NewAgentCertificateRepository() *AgentCertificateRepository {
	return &AgentCertificateRepository{db: db.GetDB()}
}

func (r *AgentCertificateRepository) UpsertActive(ctx context.Context, cert *model.AgentCertificate) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.AgentCertificate{}).
			Where("agent_id = ? AND revoked_at IS NULL", cert.AgentID).
			Update("revoked_at", time.Now().UTC()).Error; err != nil {
			return err
		}
		return tx.Create(cert).Error
	})
}

func (r *AgentCertificateRepository) RevokeByAgent(ctx context.Context, agentID uint64) error {
	return r.db.WithContext(ctx).Model(&model.AgentCertificate{}).
		Where("agent_id = ? AND revoked_at IS NULL", agentID).
		Update("revoked_at", time.Now().UTC()).Error
}

// GetLatestByAgent 返回节点最近一次签发的证书记录（issue #30 状态查询面）；
// 从未签发过返回 gorm.ErrRecordNotFound。
func (r *AgentCertificateRepository) GetLatestByAgent(ctx context.Context, agentID uint64) (*model.AgentCertificate, error) {
	var row model.AgentCertificate
	err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).
		Order("id DESC").Take(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *AgentCertificateRepository) ListRevoked(ctx context.Context) ([]*model.AgentCertificate, error) {
	var rows []*model.AgentCertificate
	err := r.db.WithContext(ctx).Where("revoked_at IS NOT NULL").Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *AgentCertificateRepository) CountRevoked(ctx context.Context) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.AgentCertificate{}).Where("revoked_at IS NOT NULL").Count(&total).Error
	return total, err
}
