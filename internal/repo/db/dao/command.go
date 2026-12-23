package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// CommandRepository 命令模板的持久化访问。
type CommandRepository struct {
	db *gorm.DB
}

func NewCommandRepository() *CommandRepository {
	return &CommandRepository{db: db.GetDB()}
}

func (r *CommandRepository) CountCustomByProject(ctx context.Context, projectID uint64) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.Command{}).
		Where("project_id = ? AND builtin = ?", projectID, false).Count(&total).Error
	return total, err
}

func (r *CommandRepository) Create(ctx context.Context, command *model.Command) error {
	return r.db.WithContext(ctx).Create(command).Error
}

func (r *CommandRepository) GetByID(ctx context.Context, id uint64) (*model.Command, error) {
	var command model.Command
	if err := r.db.WithContext(ctx).First(&command, id).Error; err != nil {
		return nil, err
	}
	return &command, nil
}

// FindByProjectTitle 查询同一作用域（项目 / 全局）下同名的命令，用于唯一性预检。
func (r *CommandRepository) FindByProjectTitle(ctx context.Context, projectID uint64, title string) (*model.Command, error) {
	var command model.Command
	if err := r.db.WithContext(ctx).
		Where("project_id = ? AND title = ?", projectID, title).
		First(&command).Error; err != nil {
		return nil, err
	}
	return &command, nil
}

// List 查询项目可见的命令：项目自定义 + 平台内置（project_id = 0）。
func (r *CommandRepository) List(ctx context.Context, projectID uint64, page, pageSize int,
	typeFilter, domain, keyword string,
) ([]*model.Command, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Command{}).
		Where("project_id = ? OR project_id = 0", projectID)
	if typeFilter != "" {
		query = query.Where("type = ?", typeFilter)
	}
	if domain != "" {
		query = query.Where("domain = ?", domain)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("title LIKE ? OR detail LIKE ? OR content LIKE ?", like, like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var commands []*model.Command
	if err := query.Order("builtin DESC, id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&commands).Error; err != nil {
		return nil, 0, err
	}
	return commands, total, nil
}

func (r *CommandRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Command{}).Where("id = ?", id).Updates(fields).Error
}

func (r *CommandRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.Command{}, id).Error
}

// ListBuiltin 返回全部平台内置命令，用于启动时补齐种子。
func (r *CommandRepository) ListBuiltin(ctx context.Context) ([]*model.Command, error) {
	var commands []*model.Command
	if err := r.db.WithContext(ctx).Where("builtin = ?", true).Find(&commands).Error; err != nil {
		return nil, err
	}
	return commands, nil
}

// ListTypes 返回命令类型清单（全局内置 + 指定项目）。
func (r *CommandRepository) ListTypes(ctx context.Context, projectID uint64) ([]string, error) {
	var types []string
	err := r.db.WithContext(ctx).Model(&model.Command{}).
		Where("project_id = ? OR project_id = 0", projectID).
		Distinct().Order("type ASC").Pluck("type", &types).Error
	return types, err
}

// ActionRepository 命令执行记录的持久化访问。
type ActionRepository struct {
	db *gorm.DB
}

func NewActionRepository() *ActionRepository {
	return &ActionRepository{db: db.GetDB()}
}

// CreateBatch 批量写入下发记录（同一事务）。
func (r *ActionRepository) CreateBatch(ctx context.Context, actions []*model.CommandAction) error {
	if len(actions) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(actions, 50).Error
}

func (r *ActionRepository) GetByID(ctx context.Context, id uint64) (*model.CommandAction, error) {
	var action model.CommandAction
	if err := r.db.WithContext(ctx).First(&action, id).Error; err != nil {
		return nil, err
	}
	return &action, nil
}

// GetMetadataByID 轮询只取身份、状态与时间。命令、凭据、参数、输出和错误正文均不加载。
func (r *ActionRepository) GetMetadataByID(ctx context.Context, id uint64) (*model.CommandAction, error) {
	var action model.CommandAction
	err := r.db.WithContext(ctx).Select("id", "project_id", "agent_id", "command_id", "batch_id", "status", "exit_code", "output_truncated", "created_at", "finished_at").First(&action, id).Error
	if err != nil {
		return nil, err
	}
	return &action, nil
}

// ActionListFilter 是执行记录列表的过滤条件。
type ActionListFilter struct {
	ProjectID uint64
	Status    string
	CommandID uint64
	AgentID   uint64
	BatchID   string
	Keyword   string
	Page      int
	PageSize  int
}

// List 分页查询执行记录。
func (r *ActionRepository) List(ctx context.Context, filter ActionListFilter) ([]*model.CommandAction, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.CommandAction{}).
		Where("project_id = ?", filter.ProjectID)
	if filter.Status != "" {
		query = query.Where("status = ?", filter.Status)
	}
	if filter.CommandID != 0 {
		query = query.Where("command_id = ?", filter.CommandID)
	}
	if filter.AgentID != 0 {
		query = query.Where("agent_id = ?", filter.AgentID)
	}
	if filter.BatchID != "" {
		query = query.Where("batch_id = ?", filter.BatchID)
	}
	if filter.Keyword != "" {
		like := "%" + filter.Keyword + "%"
		query = query.Where("command_title LIKE ? OR agent_hostname LIKE ? OR agent_ip LIKE ? OR operator_name LIKE ?",
			like, like, like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var actions []*model.CommandAction
	// 列表页不取 output（单行可到 256KB）：20 行页面可能拖回 ~5MB 文本，
	// toActionView(action, false) 也会丢弃它；详情接口仍按行取全量。
	if err := query.Omit("output").Order("id DESC").
		Offset((filter.Page - 1) * filter.PageSize).
		Limit(filter.PageSize).
		Find(&actions).Error; err != nil {
		return nil, 0, err
	}
	return actions, total, nil
}

// Lease 原子地把该节点最早的一批 pending 记录置为 running。
// 逐条 conditional update（id + status=pending），避免并发拉取重复下发。
func (r *ActionRepository) Lease(ctx context.Context, agentID uint64, limit int, now time.Time) ([]*model.CommandAction, error) {
	if limit <= 0 {
		limit = 1
	}
	var candidates []*model.CommandAction
	if err := r.db.WithContext(ctx).
		Where("agent_id = ? AND status = ?", agentID, model.CommandActionPending).
		Order("id ASC").
		Limit(limit).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	leased := make([]*model.CommandAction, 0, len(candidates))
	for _, action := range candidates {
		result := r.db.WithContext(ctx).Model(&model.CommandAction{}).
			Where("id = ? AND status = ?", action.ID, model.CommandActionPending).
			Updates(map[string]any{
				"status":     model.CommandActionRunning,
				"leased_at":  now,
				"updated_at": now,
			})
		if result.Error != nil {
			return leased, result.Error
		}
		if result.RowsAffected == 0 {
			continue
		}
		action.Status = model.CommandActionRunning
		action.LeasedAt = &now
		leased = append(leased, action)
	}
	return leased, nil
}

// MarkResult 写入执行结果；仅当记录仍属于该节点且未终结时生效。
// 返回 false 表示记录已终结（重复回传），调用方应按幂等成功处理。
func (r *ActionRepository) MarkResult(ctx context.Context, agentID, actionID uint64, fields map[string]any) (bool, error) {
	// unknown 一并接受：控制面超时收割后节点的迟到回传（issue #3）——
	// 节点实际已执行，回传结果把 unknown 收敛为真实终态，而不是被丢弃。
	result := r.db.WithContext(ctx).Model(&model.CommandAction{}).
		Where("id = ? AND agent_id = ? AND status IN ?", actionID, agentID,
			[]string{model.CommandActionPending, model.CommandActionRunning, model.CommandActionUnknown}).
		Updates(fields)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// TerminalActionStatuses 命令执行记录的终态集合：只有终态允许被清理。
// pending / running / unknown 一律不删——在途与待对账状态，删掉会让
// agent 的迟到回传落空、对账失去载体。
var TerminalActionStatuses = []string{
	model.CommandActionSuccess, model.CommandActionFailed, model.CommandActionTimeout,
}

// ActionCleanupFilter 执行记录清理条件。
type ActionCleanupFilter struct {
	ProjectID uint64
	Statuses  []string
	Before    *time.Time
}

func (r *ActionRepository) cleanupQuery(ctx context.Context, f ActionCleanupFilter) *gorm.DB {
	query := r.db.WithContext(ctx).Model(&model.CommandAction{}).
		Where("project_id = ?", f.ProjectID).
		Where("status IN ?", TerminalActionStatuses)
	if len(f.Statuses) > 0 {
		query = query.Where("status IN ?", f.Statuses)
	}
	if f.Before != nil {
		query = query.Where("created_at < ?", *f.Before)
	}
	return query
}

// CountTerminal 统计命中清理条件的执行记录数（dry-run 用）。
func (r *ActionRepository) CountTerminal(ctx context.Context, f ActionCleanupFilter) (int64, error) {
	var total int64
	if err := r.cleanupQuery(ctx, f).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// DeleteTerminal 删除命中清理条件的执行记录，返回删除行数。
func (r *ActionRepository) DeleteTerminal(ctx context.Context, f ActionCleanupFilter) (int64, error) {
	result := r.cleanupQuery(ctx, f).Delete(&model.CommandAction{})
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

// 节点被删除后写进 error 的原因：命令再也不可能被领取或回传。
const (
	FinalizeAgentActionsTimeoutMessage = "节点已删除，命令未下发（不会执行）"
	FinalizeAgentActionsUnknownMessage = "节点已删除且命令已被领取，执行结果未知（重试前先对账）"
)

// FinalizeAgentActions 收尾某节点的在途命令记录（pending → timeout，running → unknown）。
//
// 节点删除后这些记录既不会被领取也不会回传，不收尾就要等租约到期才收敛，
// 期间控制台一直显示「等待执行 / 执行中」，原因还是「节点可能离线」这种误导文案。
func (r *ActionRepository) FinalizeAgentActions(ctx context.Context, agentID uint64, now time.Time) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		pending := tx.Model(&model.CommandAction{}).
			Where("agent_id = ? AND status = ?", agentID, model.CommandActionPending).
			Updates(map[string]any{
				"status":      model.CommandActionTimeout,
				"error":       FinalizeAgentActionsTimeoutMessage,
				"finished_at": now,
				"updated_at":  now,
			})
		if pending.Error != nil {
			return pending.Error
		}
		running := tx.Model(&model.CommandAction{}).
			Where("agent_id = ? AND status = ?", agentID, model.CommandActionRunning).
			Updates(map[string]any{
				"status":      model.CommandActionUnknown,
				"error":       FinalizeAgentActionsUnknownMessage,
				"finished_at": now,
				"updated_at":  now,
			})
		if running.Error != nil {
			return running.Error
		}
		total = pending.RowsAffected + running.RowsAffected
		return nil
	})
	return total, err
}

// reapScanLimit 是 ReapExpired 单轮 running 扫描上限：running 集合通常很小，
// 上限兜底异常堆积时不至于一次拖回全表。
const reapScanLimit = 500

// ReapExpired 按语义拆分超时形态（issue #3：控制面超时 ≠ 实际执行失败）：
//   - pending 超过 pendingTTL（从未被领取，不可能有副作用）→ timeout；
//   - running 超过 leased_at + timeout + grace（节点已领取、可能已执行）→
//     unknown，迟到回传经 MarkResult 收敛；重试前必须先对账。
//
// 依赖 (status, created_at) / (status, leased_at) 索引，避免全表扫描。
func (r *ActionRepository) ReapExpired(ctx context.Context, now time.Time, pendingTTL, grace time.Duration) (int64, error) {
	pendingCutoff := now.Add(-pendingTTL)
	pending := r.db.WithContext(ctx).Model(&model.CommandAction{}).
		Where("status = ? AND created_at < ?", model.CommandActionPending, pendingCutoff).
		Updates(map[string]any{
			"status":      model.CommandActionTimeout,
			"error":       "等待超时：节点未在有效期内领取命令（节点可能离线，或未开启 control_plane.execute_commands）",
			"finished_at": now,
			"updated_at":  now,
		})
	if pending.Error != nil {
		return 0, pending.Error
	}
	total := pending.RowsAffected

	var running []*model.CommandAction
	if err := r.db.WithContext(ctx).
		Select("id", "leased_at", "timeout_sec").
		Where("status = ? AND leased_at IS NOT NULL", model.CommandActionRunning).
		Order("leased_at ASC").
		Limit(reapScanLimit).
		Find(&running).Error; err != nil {
		return total, err
	}
	for _, action := range running {
		deadline := action.LeasedAt.Add(time.Duration(action.TimeoutSec) * time.Second).Add(grace)
		if now.Before(deadline) {
			continue
		}
		result := r.db.WithContext(ctx).Model(&model.CommandAction{}).
			Where("id = ? AND status = ?", action.ID, model.CommandActionRunning).
			Updates(map[string]any{
				"status":      model.CommandActionUnknown,
				"error":       "执行结果未知：节点已领取但控制面未在超时内收到回传（节点可能已执行成功；重试前必须先对账）",
				"finished_at": now,
				"updated_at":  now,
			})
		if result.Error != nil {
			return total, result.Error
		}
		total += result.RowsAffected
	}
	return total, nil
}
