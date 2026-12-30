package dao

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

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

// AuditBatchSize leaves room for the generated key on SQLite with 999 bind parameters.
const AuditBatchSize = 40

// InsertOnce accepts one batch of logical audit events. The request ID may be
// shared by different events, including both the HTTP and business actions.
// On retry the first commit wins, including its original creation time.
func (r *AuditRepository) InsertOnce(ctx context.Context, rows []model.AuditLog) error {
	if len(rows) == 0 {
		return nil
	}
	if len(rows) > AuditBatchSize {
		return errors.New("audit batch too large")
	}
	// GORM can fill in primary keys even if a later commit or acknowledgement
	// fails. Never reuse IDs when retrying a partially acknowledged insert.
	fresh := make([]model.AuditLog, len(rows))
	keys := make([]string, 0, len(rows))
	for i, row := range rows {
		if row.WriteKey == nil || *row.WriteKey == "" {
			return errors.New("audit write key missing")
		}
		row.ID = 0
		fresh[i] = row
		keys = append(keys, *row.WriteKey)
	}
	// Error and slow-query logs can interpolate the entire batch, including
	// private details and retry keys. Limit this change to the writer session.
	// The writer reports a bounded failure class and counts instead.
	session := r.db.Session(&gorm.Session{Context: ctx, Logger: logger.Discard})
	tx := session.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "write_key"}}, DoNothing: true,
	}).Create(&fresh)
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == int64(len(rows)) {
		return nil
	}
	// Some engines count a no-op conflict as zero. Verify all keys instead
	// of declaring a short insert successful or counting duplicates twice.
	var n int64
	if err := session.Model(&model.AuditLog{}).Where("write_key IN ?", keys).Count(&n).Error; err != nil {
		return err
	}
	if n != int64(len(rows)) {
		return errors.New("audit batch not fully confirmed")
	}
	return nil
}

// AuditRowError distinguishes data/constraint errors from connection and
// timeout failures. Only the former warrant isolating bad records one by one.
func AuditRowError(err error) bool {
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		state := pg.SQLState()
		return strings.HasPrefix(state, "22") || strings.HasPrefix(state, "23")
	}
	var sqlite interface{ Code() int }
	if errors.As(err, &sqlite) {
		return sqlite.Code()&255 == 19
	} // SQLITE_CONSTRAINT
	var my *mysql.MySQLError
	if errors.As(err, &my) {
		switch my.Number {
		case 1048, 1062, 1264, 1292, 1366, 1406, 1452, 1644, 3819:
			return true
		}
	}
	return false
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
func (r *AuditRepository) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		result := deleteBatch(ctx, r.db, "audit_logs", "id", "created_at < ?", auditPurgeBatch, cutoff)
		if result.Error != nil {
			return total, result.Error
		}
		total += result.RowsAffected
		if result.RowsAffected < auditPurgeBatch {
			return total, nil
		}
	}
}
