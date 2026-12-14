package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ServiceAccountRepository 服务账号（API Key）存取。
type ServiceAccountRepository struct {
	db *gorm.DB
}

// NewServiceAccountRepository 构造仓储（依赖全局 DB，须在 db.Init 之后）。
func NewServiceAccountRepository() *ServiceAccountRepository {
	return &ServiceAccountRepository{db: db.GetDB()}
}

// Create 落库新服务账号。
func (r *ServiceAccountRepository) Create(ctx context.Context, sa *model.ServiceAccount) error {
	return r.db.WithContext(ctx).Create(sa).Error
}

// GetByID 按主键取；不存在返回 gorm.ErrRecordNotFound。
func (r *ServiceAccountRepository) GetByID(ctx context.Context, id uint64) (*model.ServiceAccount, error) {
	var sa model.ServiceAccount
	if err := r.db.WithContext(ctx).First(&sa, id).Error; err != nil {
		return nil, err
	}
	return &sa, nil
}

// GetByPrefix 按密钥前缀取（鉴权热路径：唯一索引点查）。
func (r *ServiceAccountRepository) GetByPrefix(ctx context.Context, prefix string) (*model.ServiceAccount, error) {
	var sa model.ServiceAccount
	if err := r.db.WithContext(ctx).Where("key_prefix = ?", prefix).First(&sa).Error; err != nil {
		return nil, err
	}
	return &sa, nil
}

// List 分页列出（keyword 匹配名称/前缀；projectID>0 时按项目过滤）。
func (r *ServiceAccountRepository) List(ctx context.Context, page, pageSize int,
	keyword string, projectID uint64,
) ([]*model.ServiceAccount, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.ServiceAccount{})
	if projectID > 0 {
		q = q.Where("project_id = ?", projectID)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("name LIKE ? OR key_prefix LIKE ?", like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.ServiceAccount
	if err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// Update 按主键更新指定列（fields 为列名 → 值）。
func (r *ServiceAccountRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.ServiceAccount{}).Where("id = ?", id).Updates(fields).Error
}

// TouchLastUsed 刷新最近使用时间（鉴权热路径，调用方按节流窗口调用）。
func (r *ServiceAccountRepository) TouchLastUsed(ctx context.Context, id uint64, at time.Time) error {
	return r.db.WithContext(ctx).Model(&model.ServiceAccount{}).
		Where("id = ?", id).Update("last_used_at", at).Error
}
