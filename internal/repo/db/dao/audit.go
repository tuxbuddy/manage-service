package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

// AuditRepository 审计日志与用户覆盖权限。
type AuditRepository struct {
	db *gorm.DB
}

func NewAuditRepository() *AuditRepository {
	return &AuditRepository{db: db.GetDB()}
}

func (r *AuditRepository) Create(ctx context.Context, log *model.AuditLog) error {
	return r.db.WithContext(ctx).Create(log).Error
}

type AuditFilter struct {
	UserID   uint64
	Action   string
	Path     string
	Keyword  string
	From     *time.Time
	To       *time.Time
	Page     int
	PageSize int
}

func (r *AuditRepository) List(ctx context.Context, filter AuditFilter) ([]*model.AuditLog, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.AuditLog{})
	if filter.UserID > 0 {
		query = query.Where("user_id = ?", filter.UserID)
	}
	if filter.Action != "" {
		query = query.Where("action = ?", filter.Action)
	}
	if filter.Path != "" {
		query = query.Where("path LIKE ?", filter.Path+"%")
	}
	if filter.Keyword != "" {
		like := "%" + filter.Keyword + "%"
		query = query.Where("username LIKE ? OR path LIKE ? OR detail LIKE ?", like, like, like)
	}
	if filter.From != nil {
		query = query.Where("created_at >= ?", *filter.From)
	}
	if filter.To != nil {
		query = query.Where("created_at <= ?", *filter.To)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, pageSize := filter.Page, filter.PageSize
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 20
	}
	var rows []*model.AuditLog
	err := query.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

func (r *AuditRepository) ListPermissions(ctx context.Context, userID uint64) ([]*model.UserPermission, error) {
	var rows []*model.UserPermission
	err := r.db.WithContext(ctx).Where("user_id = ?", userID).Order("path ASC").Find(&rows).Error
	return rows, err
}

func (r *AuditRepository) UpsertPermission(ctx context.Context, permission *model.UserPermission) error {
	return r.db.WithContext(ctx).Where("user_id = ? AND path = ?", permission.UserID, permission.Path).
		Assign("actions", permission.Actions).FirstOrCreate(permission).Error
}

func (r *AuditRepository) DeletePermission(ctx context.Context, userID uint64, path string) error {
	return r.db.WithContext(ctx).Where("user_id = ? AND path = ?", userID, path).
		Delete(&model.UserPermission{}).Error
}
