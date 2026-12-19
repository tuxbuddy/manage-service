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

// CreateBatch 批量插入审计行；50 行/批（19 列≈950 参数）兼容 SQLite 999
// 参数上限，同时把数据库往返次数降到 1/50。
func (r *AuditRepository) CreateBatch(ctx context.Context, logs []*model.AuditLog) error {
	if len(logs) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(logs, 50).Error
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
	// 以下为 issue #33 查询扩展：按主体 / 语义动作 / 请求标识过滤。
	ActorType string
	ActorID   string
	// SemanticAction 精确匹配语义动作；HighRisk=true 时改按高危动作集
	// IN 过滤（判据 2：高危动作可枚举查询）。
	SemanticAction string
	HighRisk       bool
	RequestID      string
	// AfterID 游标翻页：只返回 id < AfterID 的行（id DESC 稳定全序，
	// 判据 5）；0 = 偏移翻页。
	AfterID uint64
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
	// issue #33：主体 / 语义动作 / 请求标识过滤。
	if filter.ActorType != "" {
		query = query.Where("actor_type = ?", filter.ActorType)
	}
	if filter.ActorID != "" {
		query = query.Where("actor_id = ?", filter.ActorID)
	}
	if filter.HighRisk {
		query = query.Where("semantic_action IN ?", model.HighRiskSemanticActions())
	} else if filter.SemanticAction != "" {
		query = query.Where("semantic_action = ?", filter.SemanticAction)
	}
	if filter.RequestID != "" {
		query = query.Where("request_id = ?", filter.RequestID)
	}
	// total 按过滤条件（不含游标推进）统计，游标模式下语义为「剩余总数」。
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if filter.AfterID > 0 {
		query = query.Where("id < ?", filter.AfterID)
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
	// 稳定全序：id DESC（主键唯一 tiebreaker，判据 5）。
	query = query.Order("id DESC")
	if filter.AfterID == 0 {
		query = query.Offset((page - 1) * pageSize)
	}
	err := query.Limit(pageSize).Find(&rows).Error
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
