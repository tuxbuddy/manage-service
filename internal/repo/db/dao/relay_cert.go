package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RelayCertificateRepository 管理控制面签发的中继节点证书（manage-service#81）。
type RelayCertificateRepository struct {
	db *gorm.DB
}

func NewRelayCertificateRepository() *RelayCertificateRepository {
	return &RelayCertificateRepository{db: db.GetDB()}
}

// UpsertActive 把该中继节点旧的未吊销证书置为吊销（轮换），并写入新证书。
func (r *RelayCertificateRepository) UpsertActive(ctx context.Context, cert *model.RelayCertificate) error {
	now := time.Now().UTC()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.RelayCertificate{}).
			Where("relay_node_id = ? AND revoked_at IS NULL", cert.RelayNodeID).
			Update("revoked_at", now).Error; err != nil {
			return err
		}
		return tx.Create(cert).Error
	})
}

// RevokeByRelayNode 吊销该节点全部未吊销证书，返回受影响行数。
func (r *RelayCertificateRepository) RevokeByRelayNode(ctx context.Context, relayNodeID uint64) (int64, error) {
	res := r.db.WithContext(ctx).Model(&model.RelayCertificate{}).
		Where("relay_node_id = ? AND revoked_at IS NULL", relayNodeID).
		Update("revoked_at", time.Now().UTC())
	return res.RowsAffected, res.Error
}

// GetLatestByRelayNode 返回该节点最近一次签发的证书（含已吊销/过期记录）。
func (r *RelayCertificateRepository) GetLatestByRelayNode(ctx context.Context, relayNodeID uint64) (*model.RelayCertificate, error) {
	var row model.RelayCertificate
	if err := r.db.WithContext(ctx).Where("relay_node_id = ?", relayNodeID).
		Order("id DESC").Take(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// GetActiveByRelayNode 返回该节点当前未吊销且未过期的最新证书。
func (r *RelayCertificateRepository) GetActiveByRelayNode(ctx context.Context, relayNodeID uint64, now time.Time) (*model.RelayCertificate, error) {
	var row model.RelayCertificate
	if err := r.db.WithContext(ctx).
		Where("relay_node_id = ? AND revoked_at IS NULL AND not_after > ?", relayNodeID, now).
		Order("id DESC").Take(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// GetByID 按证书记录 ID 查询（agent 取证书包时校验归属）。
func (r *RelayCertificateRepository) GetByID(ctx context.Context, id uint64) (*model.RelayCertificate, error) {
	var row model.RelayCertificate
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ListRevoked 列出全部已吊销的中继证书，供 /api/v1/agent-ca/crl 汇总。
func (r *RelayCertificateRepository) ListRevoked(ctx context.Context) ([]*model.RelayCertificate, error) {
	var rows []*model.RelayCertificate
	err := r.db.WithContext(ctx).Where("revoked_at IS NOT NULL").Order("id ASC").Find(&rows).Error
	return rows, err
}

// ListRenewDue 列出进入续签窗口（not_after <= before）且未吊销的证书。
func (r *RelayCertificateRepository) ListRenewDue(ctx context.Context, before time.Time) ([]*model.RelayCertificate, error) {
	var rows []*model.RelayCertificate
	err := r.db.WithContext(ctx).
		Where("revoked_at IS NULL AND not_after <= ?", before).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

// CountActiveByNodeID 统计 node_id 绑定下未吊销证书数（审计/测试辅助）。
func (r *RelayCertificateRepository) CountActiveByNodeID(ctx context.Context, nodeID string) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.RelayCertificate{}).
		Where("node_id = ? AND revoked_at IS NULL", nodeID).Count(&total).Error
	return total, err
}
