package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// VulnRepository 漏洞发现与扫描记录。
type VulnRepository struct{ db *gorm.DB }

func NewVulnRepository() *VulnRepository { return &VulnRepository{db: db.GetDB()} }

// OpenFindingsByAgentSource 返回节点指定来源当前 open 的发现行（对账基线）。
// 对账必须按 source 隔离：OSV/OCSA/插件各自只对账自己的发现，否则任一来源
// 上报都会把其它来源仍存在的漏洞误标 resolved。
func (r *VulnRepository) OpenFindingsByAgentSource(ctx context.Context, agentID uint64,
	source string,
) ([]*model.VulnerabilityFinding, error) {
	var rows []*model.VulnerabilityFinding
	err := r.db.WithContext(ctx).
		Where("agent_id = ? AND status = ? AND source = ?", agentID, model.VulnStatusOpen, source).
		Find(&rows).Error
	return rows, err
}

// CreateFindings 批量插入新发现。
func (r *VulnRepository) CreateFindings(ctx context.Context, rows []*model.VulnerabilityFinding) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(rows, 500).Error
}

// TouchFindings 刷新仍在节点的发现的 last_seen_at。
func (r *VulnRepository) TouchFindings(ctx context.Context, ids []uint64, seenAt time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.VulnerabilityFinding{}).
		Where("id IN ?", ids).
		Updates(map[string]any{"last_seen_at": seenAt, "updated_at": time.Now().UTC()}).Error
}

// ResolveFindings 把不再出现在节点清单里的发现标记 resolved。
func (r *VulnRepository) ResolveFindings(ctx context.Context, ids []uint64, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.VulnerabilityFinding{}).
		Where("id IN ?", ids).
		Updates(map[string]any{"status": model.VulnStatusResolved, "resolved_at": at,
			"updated_at": time.Now().UTC()}).Error
}

// VulnFilter 项目维度发现列表过滤条件。
type VulnFilter struct {
	Severity string
	Status   string
	AgentID  uint64
	Keyword  string
	Page     int
	PageSize int
}

// ListForProject 返回项目内发现（分页 + 过滤），按严重度、包名稳定排序。
func (r *VulnRepository) ListForProject(ctx context.Context, projectID uint64, f VulnFilter) (
	[]*model.VulnerabilityFinding, int64, error,
) {
	query := r.db.WithContext(ctx).Model(&model.VulnerabilityFinding{}).Where("project_id = ?", projectID)
	if f.Severity != "" {
		query = query.Where("severity = ?", f.Severity)
	}
	if f.Status != "" {
		query = query.Where("status = ?", f.Status)
	}
	if f.AgentID != 0 {
		query = query.Where("agent_id = ?", f.AgentID)
	}
	if f.Keyword != "" {
		like := "%" + f.Keyword + "%"
		// LIKE 三方言通用（sqlite 默认 ASCII 不区分大小写）；不做 ILIKE/LOWER，
		// 与 inventory 关键字过滤同口径。
		query = query.Where("cve_id LIKE ? OR vulnerability_id LIKE ? OR package_name LIKE ?", like, like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	f.Page, f.PageSize = paging.Normalize(f.Page, f.PageSize, 50, 200)
	var rows []*model.VulnerabilityFinding
	err := query.Order(severityOrderClause + ", package_name ASC, id ASC").
		Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).Find(&rows).Error
	return rows, total, err
}

// ListForAgent 返回节点维度发现（实例详情页复用）。
func (r *VulnRepository) ListForAgent(ctx context.Context, agentID uint64, onlyOpen bool, limit int) (
	[]*model.VulnerabilityFinding, error,
) {
	query := r.db.WithContext(ctx).Where("agent_id = ?", agentID)
	if onlyOpen {
		query = query.Where("status = ?", model.VulnStatusOpen)
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var rows []*model.VulnerabilityFinding
	err := query.Order(severityOrderClause + ", package_name ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// SummaryBySeverity 返回项目内 open 发现按严重度计数。
func (r *VulnRepository) SummaryBySeverity(ctx context.Context, projectID uint64) (map[string]int64, error) {
	var raw []struct {
		Severity string
		Count    int64
	}
	err := r.db.WithContext(ctx).Model(&model.VulnerabilityFinding{}).
		Select("severity, COUNT(*) AS count").
		Where("project_id = ? AND status = ?", projectID, model.VulnStatusOpen).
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

// CreateRun 落一条扫描记录。
func (r *VulnRepository) CreateRun(ctx context.Context, run *model.VulnScanRun) error {
	return r.db.WithContext(ctx).Create(run).Error
}

// FinishRun 回填扫描终态与差量计数。
func (r *VulnRepository) FinishRun(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.VulnScanRun{}).Where("id = ?", id).Updates(fields).Error
}

// ListRuns 返回项目扫描历史（新→旧）。
func (r *VulnRepository) ListRuns(ctx context.Context, projectID uint64, limit int) ([]*model.VulnScanRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var rows []*model.VulnScanRun
	err := r.db.WithContext(ctx).
		Where("project_id = ?", projectID).
		Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// LastRun 返回项目最近一次扫描（无则 nil）。
func (r *VulnRepository) LastRun(ctx context.Context, projectID uint64) (*model.VulnScanRun, error) {
	var row model.VulnScanRun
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

// ReplaceAdvisory 一个事务内刷新单条公告的匹配行（先删后插：公告修订
// 后行集会变，幂等且自动收敛），issue #113。
func (r *VulnRepository) ReplaceAdvisory(ctx context.Context, saID string,
	rows []*model.VulnAdvisory,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("sa_id = ?", saID).Delete(&model.VulnAdvisory{}).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		return tx.CreateInBatches(rows, 500).Error
	})
}

// ListAdvisoriesByMajor 加载某主版本产品（OC8/OC9…）的全部匹配行到内存
// （公告总量小，扫描内一次装载多节点共享）。
func (r *VulnRepository) ListAdvisoriesByMajor(ctx context.Context, major string) (
	[]*model.VulnAdvisory, error,
) {
	var rows []*model.VulnAdvisory
	err := r.db.WithContext(ctx).
		Where("product_id LIKE ?", "OC"+major+"-%").
		Find(&rows).Error
	return rows, err
}

// LastAdvisoryIngestedAt 返回最近一次入库时间（空表返回零值），供
// 入库新鲜度守卫使用。
func (r *VulnRepository) LastAdvisoryIngestedAt(ctx context.Context) (time.Time, error) {
	var row model.VulnAdvisory
	err := r.db.WithContext(ctx).Order("ingested_at DESC").First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	return row.IngestedAt, nil
}
