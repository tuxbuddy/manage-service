// task_unified.go 统一 Task Domain 的跨域只读投影（issue #3 验收第 1 条）：
// 命令 / 运维 / 仓库 / 远程诊断四张任务表各自输出 task.TaskItem 形态的行，
// 供 internal/app/task 聚合、归一化状态后合并查询。只读，不改域内状态机。
package dao

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/pkg/taskstate"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// unifiedNotFound 判定记录不存在（dao 包没有共享的 isNotFound 助手）。
func unifiedNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

// unifiedKeyword 把关键词包成 LIKE 模式（空关键词返回零值）。
func unifiedKeyword(keyword string) string {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return ""
	}
	return "%" + keyword + "%"
}

func formatTimePtr(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

// ---- command 域：command_actions（一行 = 一次命令下发到单个节点）----

// ListUnified 命令域投影（按创建时间倒序，供统一查询面合并排序）。
func (r *ActionRepository) ListUnified(ctx context.Context, projectIDs []uint64,
	keyword string, limit int,
) ([]*taskstate.TaskItem, error) {
	query := r.db.WithContext(ctx).Model(&model.CommandAction{})
	if len(projectIDs) > 0 {
		query = query.Where("project_id IN ?", projectIDs)
	}
	if like := unifiedKeyword(keyword); like != "" {
		query = query.Where("command_title LIKE ? OR command_line LIKE ?", like, like)
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	var rows []*model.CommandAction
	if err := query.Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]*taskstate.TaskItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, &taskstate.TaskItem{
			Domain: taskstate.DomainCommand, TaskID: row.ID, BatchID: row.BatchID,
			ProjectID: row.ProjectID, Kind: row.CommandTitle,
			RawStatus: row.Status, AttemptID: row.AttemptID,
			OperatorName: row.OperatorName, AgentID: row.AgentID,
			Summary:    row.CommandLine,
			CreatedAt:  formatTime(row.CreatedAt),
			StartedAt:  formatTimePtr(row.StartedAt),
			FinishedAt: formatTimePtr(row.FinishedAt),
		})
	}
	return items, nil
}

// GetUnified 命令域单条投影。
func (r *ActionRepository) GetUnified(ctx context.Context, actionID uint64,
) ([]*taskstate.TaskItem, error) {
	var row model.CommandAction
	if err := r.db.WithContext(ctx).Where("id = ?", actionID).First(&row).Error; err != nil {
		if unifiedNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return []*taskstate.TaskItem{{
		Domain: taskstate.DomainCommand, TaskID: row.ID, BatchID: row.BatchID,
		ProjectID: row.ProjectID, Kind: row.CommandTitle,
		RawStatus: row.Status, AttemptID: row.AttemptID,
		OperatorName: row.OperatorName, AgentID: row.AgentID,
		Summary:    row.CommandLine,
		CreatedAt:  formatTime(row.CreatedAt),
		StartedAt:  formatTimePtr(row.StartedAt),
		FinishedAt: formatTimePtr(row.FinishedAt),
	}}, nil
}

// ---- ops 域：ops_tasks（一次意图，多目标聚合）----

// ListUnified 运维域投影（任务级；target 明细走 ops 原生接口）。
func (r *OpsTaskRepository) ListUnified(ctx context.Context, projectIDs []uint64,
	keyword string, limit int,
) ([]*taskstate.TaskItem, error) {
	query := r.db.WithContext(ctx).Model(&model.OpsTask{})
	if len(projectIDs) > 0 {
		query = query.Where("project_id IN ?", projectIDs)
	}
	if like := unifiedKeyword(keyword); like != "" {
		query = query.Where("summary LIKE ? OR action LIKE ?", like, like)
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	var rows []*model.OpsTask
	if err := query.Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]*taskstate.TaskItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, &taskstate.TaskItem{
			Domain: taskstate.DomainOps, TaskID: row.ID,
			ProjectID: row.ProjectID, Kind: row.Action,
			RawStatus: row.Status, AttemptID: row.AttemptID,
			OperatorName: row.CreatorName, Summary: row.Summary,
			CreatedAt:  formatTime(row.CreatedAt),
			FinishedAt: formatTimePtr(row.FinishedAt),
		})
	}
	return items, nil
}

// GetUnified 运维域单条投影。
func (r *OpsTaskRepository) GetUnified(ctx context.Context, taskID uint64,
) ([]*taskstate.TaskItem, error) {
	var row model.OpsTask
	if err := r.db.WithContext(ctx).Where("id = ?", taskID).First(&row).Error; err != nil {
		if unifiedNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return []*taskstate.TaskItem{{
		Domain: taskstate.DomainOps, TaskID: row.ID,
		ProjectID: row.ProjectID, Kind: row.Action,
		RawStatus: row.Status, AttemptID: row.AttemptID,
		OperatorName: row.CreatorName, Summary: row.Summary,
		CreatedAt:  formatTime(row.CreatedAt),
		FinishedAt: formatTimePtr(row.FinishedAt),
	}}, nil
}

// ---- repository 域：repository_tasks（同步/发布/迁移等控制面任务）----

// repoNamesFor 批量解析仓库 id → 名称（投影层一次 IN 查询；manage-frontend#21：
// 工作台/任务总览的仓库列链接与重试/取消入口依赖 repository_id + name）。
func (r *TaskRepository) repoNamesFor(ctx context.Context, ids []uint64) map[uint64]string {
	out := map[uint64]string{}
	if len(ids) == 0 {
		return out
	}
	var rows []struct {
		ID   uint64 `gorm:"column:id"`
		Name string `gorm:"column:name"`
	}
	if err := r.db.WithContext(ctx).Table("repositories").
		Select("id, name").Where("id IN ?", ids).Scan(&rows).Error; err != nil {
		return out
	}
	for _, row := range rows {
		out[row.ID] = row.Name
	}
	return out
}

// storageNodeNamesFor 批量解析存储节点 id → 名称（缺省给 node-<id> 形态）。
func (r *TaskRepository) storageNodeNamesFor(ctx context.Context, ids []uint64) map[uint64]string {
	out := map[uint64]string{}
	if len(ids) == 0 {
		return out
	}
	var rows []struct {
		ID   uint64 `gorm:"column:id"`
		Name string `gorm:"column:name"`
	}
	if err := r.db.WithContext(ctx).Table("repository_storage_nodes").
		Select("id, name").Where("id IN ?", ids).Scan(&rows).Error; err != nil {
		return out
	}
	for _, row := range rows {
		out[row.ID] = row.Name
	}
	return out
}

// repositoryTaskItem 单行投影（名称解析由调用方批量传入）。
func repositoryTaskItem(row *model.RepositoryTask,
	repoNames, nodeNames map[uint64]string,
) *taskstate.TaskItem {
	item := &taskstate.TaskItem{
		Domain: taskstate.DomainRepository, TaskID: row.ID,
		ProjectID: row.ProjectID, Kind: row.Type,
		RawStatus: row.Status, FencingToken: row.FencingToken,
		RepositoryID: row.RepositoryID,
		Trigger:      row.TriggerSource,
		Total:        row.Total, Succeeded: row.Succeeded, Failed: row.Failed,
		Summary:    row.Summary,
		CreatedAt:  formatTime(row.CreatedAt),
		StartedAt:  formatTimePtr(row.StartedAt),
		FinishedAt: formatTimePtr(row.FinishedAt),
	}
	if row.RepositoryID > 0 {
		item.RepositoryName = repoNames[row.RepositoryID]
	}
	if row.StorageNodeID > 0 {
		if name := nodeNames[row.StorageNodeID]; name != "" {
			item.StorageNodeName = name
		} else {
			item.StorageNodeName = fmt.Sprintf("node-%d", row.StorageNodeID)
		}
	}
	return item
}

// ListUnified 仓库域投影；项目可见性覆盖 repository_tasks.project_id 直填
// 与 repository 归属两条路径。名称解析每轮各一次 IN 批量查询。
func (r *TaskRepository) ListUnified(ctx context.Context, projectIDs []uint64,
	keyword string, limit int,
) ([]*taskstate.TaskItem, error) {
	query := r.db.WithContext(ctx).Model(&model.RepositoryTask{})
	if len(projectIDs) > 0 {
		query = query.Where(
			"project_id IN ? OR repository_id IN (SELECT id FROM repositories WHERE project_id IN ?)",
			projectIDs, projectIDs)
	}
	if like := unifiedKeyword(keyword); like != "" {
		query = query.Where("summary LIKE ? OR type LIKE ?", like, like)
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	var rows []*model.RepositoryTask
	if err := query.Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	repoIDs := make([]uint64, 0, len(rows))
	nodeIDs := make([]uint64, 0, len(rows))
	for _, row := range rows {
		if row.RepositoryID > 0 {
			repoIDs = append(repoIDs, row.RepositoryID)
		}
		if row.StorageNodeID > 0 {
			nodeIDs = append(nodeIDs, row.StorageNodeID)
		}
	}
	repoNames := r.repoNamesFor(ctx, repoIDs)
	nodeNames := r.storageNodeNamesFor(ctx, nodeIDs)
	items := make([]*taskstate.TaskItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, repositoryTaskItem(row, repoNames, nodeNames))
	}
	return items, nil
}

// GetUnified 仓库域单条投影。
func (r *TaskRepository) GetUnified(ctx context.Context, taskID uint64,
) ([]*taskstate.TaskItem, error) {
	var row model.RepositoryTask
	if err := r.db.WithContext(ctx).Where("id = ?", taskID).First(&row).Error; err != nil {
		if unifiedNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	repoNames := r.repoNamesFor(ctx, []uint64{row.RepositoryID})
	nodeNames := r.storageNodeNamesFor(ctx, []uint64{row.StorageNodeID})
	return []*taskstate.TaskItem{repositoryTaskItem(&row, repoNames, nodeNames)}, nil
}

// ---- diagnosis 域：diagnosis_tasks（issue #9，一行 = 一次单节点诊断）----

// ListUnified 诊断域投影（诊断状态即统一状态，NormalizeState 原样透传）。
func (r *DiagnosisRepository) ListUnified(ctx context.Context, projectIDs []uint64,
	keyword string, limit int,
) ([]*taskstate.TaskItem, error) {
	query := r.db.WithContext(ctx).Model(&model.DiagnosisTask{})
	if len(projectIDs) > 0 {
		query = query.Where("project_id IN ?", projectIDs)
	}
	if like := unifiedKeyword(keyword); like != "" {
		query = query.Where("summary LIKE ? OR template LIKE ?", like, like)
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	var rows []*model.DiagnosisTask
	if err := query.Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]*taskstate.TaskItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, diagnosisTaskItem(row))
	}
	return items, nil
}

// GetUnified 诊断域单条投影。
func (r *DiagnosisRepository) GetUnified(ctx context.Context, taskID uint64,
) ([]*taskstate.TaskItem, error) {
	var row model.DiagnosisTask
	if err := r.db.WithContext(ctx).Where("id = ?", taskID).First(&row).Error; err != nil {
		if unifiedNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return []*taskstate.TaskItem{diagnosisTaskItem(&row)}, nil
}

func diagnosisTaskItem(row *model.DiagnosisTask) *taskstate.TaskItem {
	return &taskstate.TaskItem{
		Domain: taskstate.DomainDiagnosis, TaskID: row.ID,
		ProjectID: row.ProjectID, Kind: row.Template,
		RawStatus: row.Status, AttemptID: row.AttemptID,
		AgentID:      row.AgentID,
		ResourceID:   row.ResourceID,
		OperatorName: row.OperatorName, Summary: row.Summary,
		CreatedAt:  formatTime(row.CreatedAt),
		StartedAt:  formatTimePtr(row.StartedAt),
		FinishedAt: formatTimePtr(row.FinishedAt),
	}
}
