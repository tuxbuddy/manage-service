package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RelayOpenEventRepository 中继 OPEN 审计事件（manage-service#82）持久化访问。
type RelayOpenEventRepository struct {
	db *gorm.DB
}

func NewRelayOpenEventRepository() *RelayOpenEventRepository {
	return &RelayOpenEventRepository{db: db.GetDB()}
}

// RelayOpenEventFilter 是 OPEN 审计查询过滤条件。
type RelayOpenEventFilter struct {
	ProjectID uint64
	NodeID    string
	Result    string
	TraceID   string
	Target    string
	Service   string
	From      *time.Time
	To        *time.Time
	Page      int
	PageSize  int
}

// Insert 批量写入 OPEN 审计事件。
func (r *RelayOpenEventRepository) Insert(ctx context.Context, rows []*model.RelayOpenEvent) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(rows, 200).Error
}

// List 按项目分页查询 OPEN 审计事件（按 ID 倒序）。
func (r *RelayOpenEventRepository) List(ctx context.Context, f RelayOpenEventFilter) ([]*model.RelayOpenEvent, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.RelayOpenEvent{}).Where("project_id = ?", f.ProjectID)
	if f.NodeID != "" {
		q = q.Where("node_id = ?", f.NodeID)
	}
	if f.Result != "" {
		q = q.Where("result = ?", f.Result)
	}
	if f.TraceID != "" {
		q = q.Where("trace_id = ?", f.TraceID)
	}
	if f.Target != "" {
		q = q.Where("target = ?", f.Target)
	}
	if f.Service != "" {
		q = q.Where("service = ?", f.Service)
	}
	if f.From != nil {
		q = q.Where("observed_at >= ?", *f.From)
	}
	if f.To != nil {
		q = q.Where("observed_at <= ?", *f.To)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, pageSize := f.Page, f.PageSize
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	var rows []*model.RelayOpenEvent
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

// DeleteBefore 删除 observed_at 早于 cutoff 的记录（保留期清理）。
func (r *RelayOpenEventRepository) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Where("observed_at < ?", cutoff).Delete(&model.RelayOpenEvent{})
	return res.RowsAffected, res.Error
}
