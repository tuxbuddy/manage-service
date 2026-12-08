package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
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
	if pageSize <= 0 {
		pageSize = 20
	}
	// 超上限按上限裁剪（之前直接退回 20 条，调用方拿到 size=500、数据只有 20 条，容易误判）。
	if pageSize > 200 {
		pageSize = 200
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

// auditPurgeBatch 是单轮清理的行数上限：审计表是追加型大表，一次性 DELETE
// 会长时间持锁（SQLite 写阻塞读、MySQL 大事务 binlog 压力），分批直到清完。
const auditPurgeBatch = 5000

// DeleteBefore 分批清理 cutoff 之前的审计日志，返回总删除行数。
// id IN (子查询 LIMIT) 的写法在 SQLite 与 MySQL 上均可执行（SQLite 不保证
// 开启 DELETE ... LIMIT 编译开关）；子查询走 (created_at) 索引。
func (r *AuditRepository) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		result := r.db.WithContext(ctx).Exec(
			"DELETE FROM audit_logs WHERE id IN (SELECT id FROM audit_logs WHERE created_at < ? LIMIT ?)",
			cutoff, auditPurgeBatch,
		)
		if result.Error != nil {
			return total, result.Error
		}
		total += result.RowsAffected
		if result.RowsAffected < auditPurgeBatch {
			return total, nil
		}
	}
}
