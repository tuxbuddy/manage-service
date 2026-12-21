package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// severityOrderClause 按严重度从高到低排序（CASE 方言兼容 sqlite/MySQL/PG）。
// 直接字符串 DESC 会把 LOW 排在 HIGH 前（字典序），与页面展示语义相反。
const severityOrderClause = "CASE severity WHEN 'CRITICAL' THEN 0 WHEN 'HIGH' THEN 1 " +
	"WHEN 'MEDIUM' THEN 2 WHEN 'LOW' THEN 3 ELSE 4 END ASC"

// BaselineRepository 安全基线发现与扫描记录（TuxBuddy#35 一期，#116）。
type BaselineRepository struct{ db *gorm.DB }

func NewBaselineRepository() *BaselineRepository { return &BaselineRepository{db: db.GetDB()} }

// OpenFindingsByAgent 返回节点当前 open 的发现行（对账基线，含 engine）。
func (r *BaselineRepository) OpenFindingsByAgent(ctx context.Context, agentID uint64) ([]*model.BaselineFinding, error) {
	var rows []*model.BaselineFinding
	err := r.db.WithContext(ctx).
		Where("agent_id = ? AND status = ?", agentID, model.BaselineStatusOpen).Find(&rows).Error
	return rows, err
}

// CreateFindings 批量插入新发现。
func (r *BaselineRepository) CreateFindings(ctx context.Context, rows []*model.BaselineFinding) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(rows, 500).Error
}

// TouchFindings 刷新仍不合规的发现的 last_seen_at。
func (r *BaselineRepository) TouchFindings(ctx context.Context, ids []uint64, seenAt time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.BaselineFinding{}).
		Where("id IN ?", ids).
		Updates(map[string]any{"last_seen_at": seenAt, "updated_at": time.Now().UTC()}).Error
}

// ResolveFindings 把最近一次扫描不再出现的发现标记 resolved。
func (r *BaselineRepository) ResolveFindings(ctx context.Context, ids []uint64, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.BaselineFinding{}).
		Where("id IN ?", ids).
		Updates(map[string]any{"status": model.BaselineStatusResolved, "resolved_at": at,
			"updated_at": time.Now().UTC()}).Error
}

// BaselineFilter 项目维度发现列表过滤条件。
type BaselineFilter struct {
	Severity string
	Status   string
	Engine   string
	AgentID  uint64
	Keyword  string
	Page     int
	PageSize int
}

// ListForProject 返回项目内发现（分页 + 过滤），按严重度、标识稳定排序。
func (r *BaselineRepository) ListForProject(ctx context.Context, projectID uint64, f BaselineFilter) (
	[]*model.BaselineFinding, int64, error,
) {
	query := r.db.WithContext(ctx).Model(&model.BaselineFinding{}).Where("project_id = ?", projectID)
	if f.Severity != "" {
		query = query.Where("severity = ?", f.Severity)
	}
	if f.Status != "" {
		query = query.Where("status = ?", f.Status)
	}
	if f.Engine != "" {
		query = query.Where("engine = ?", f.Engine)
	}
	if f.AgentID != 0 {
		query = query.Where("agent_id = ?", f.AgentID)
	}
	if f.Keyword != "" {
		like := "%" + f.Keyword + "%"
		// LIKE 三方言通用（sqlite 默认 ASCII 不区分大小写）；与 vuln 同口径。
		query = query.Where("baseline_id LIKE ? OR title LIKE ?", like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	f.Page, f.PageSize = paging.Normalize(f.Page, f.PageSize, 50, 200)
	var rows []*model.BaselineFinding
	// severity 是归一后的枚举字符串（CRITICAL/HIGH/MEDIUM/LOW/UNKNOWN），
	// 不能按字典序 DESC 排（会把 LOW 排到 HIGH 前），用显式严重度秩排序。
	err := query.Order(severityOrderClause + ", baseline_id ASC, id ASC").
		Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).Find(&rows).Error
	return rows, total, err
}

// ListForAgent 返回节点维度发现（实例详情页复用）。
func (r *BaselineRepository) ListForAgent(ctx context.Context, agentID uint64, onlyOpen bool, limit int) (
	[]*model.BaselineFinding, error,
) {
	query := r.db.WithContext(ctx).Where("agent_id = ?", agentID)
	if onlyOpen {
		query = query.Where("status = ?", model.BaselineStatusOpen)
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var rows []*model.BaselineFinding
	err := query.Order(severityOrderClause + ", baseline_id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// SummaryBySeverity 返回项目内 open 发现按严重度计数。
func (r *BaselineRepository) SummaryBySeverity(ctx context.Context, projectID uint64) (map[string]int64, error) {
	var raw []struct {
		Severity string
		Count    int64
	}
	err := r.db.WithContext(ctx).Model(&model.BaselineFinding{}).
		Select("severity, COUNT(*) AS count").
		Where("project_id = ? AND status = ?", projectID, model.BaselineStatusOpen).
		Group("severity").Scan(&raw).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(raw))
	for _, item := range raw {
		out[item.Severity] = item.Count
	}
	return out, nil
}

// SummaryByEngine 返回项目内 open 发现按引擎计数（基线特有：oscap/Lynis
// 双引擎口径，前端按引擎过滤展示）。
func (r *BaselineRepository) SummaryByEngine(ctx context.Context, projectID uint64) (map[string]int64, error) {
	var raw []struct {
		Engine string
		Count  int64
	}
	err := r.db.WithContext(ctx).Model(&model.BaselineFinding{}).
		Select("engine, COUNT(*) AS count").
		Where("project_id = ? AND status = ?", projectID, model.BaselineStatusOpen).
		Group("engine").Scan(&raw).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(raw))
	for _, item := range raw {
		out[item.Engine] = item.Count
	}
	return out, nil
}

// CreateRun 落一条扫描记录。
func (r *BaselineRepository) CreateRun(ctx context.Context, run *model.BaselineScanRun) error {
	return r.db.WithContext(ctx).Create(run).Error
}

// FinishRun 回填扫描终态与计数。
func (r *BaselineRepository) FinishRun(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.BaselineScanRun{}).Where("id = ?", id).Updates(fields).Error
}

// ListRuns 返回项目扫描历史（新→旧）。
func (r *BaselineRepository) ListRuns(ctx context.Context, projectID uint64, limit int) ([]*model.BaselineScanRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var rows []*model.BaselineScanRun
	err := r.db.WithContext(ctx).
		Where("project_id = ?", projectID).
		Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// LastRun 返回项目最近一次扫描（无则 nil）。
func (r *BaselineRepository) LastRun(ctx context.Context, projectID uint64) (*model.BaselineScanRun, error) {
	var row model.BaselineScanRun
	err := r.db.WithContext(ctx).
		Where("project_id = ?", projectID).
		Order("id DESC").First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}
