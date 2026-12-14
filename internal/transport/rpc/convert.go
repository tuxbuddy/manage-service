package rpc

import (
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/agent"
	"github.com/tuxbuddy/manage-service/internal/app/command"
	"github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi"
)

// agentOnlineYes 是领域层「在线」标记（领域服务用字符串而非 bool，见 agent.View.Online）。
const agentOnlineYes = "yes"

// toUint64Slice 把 thrift 的 i64 列表转成领域层用的 uint64 列表。
func toUint64Slice(in []int64) []uint64 {
	out := make([]uint64, 0, len(in))
	for _, v := range in {
		if v > 0 {
			out = append(out, uint64(v))
		}
	}
	return out
}

// formatTime 时间转 RFC3339；零值返回空串（不伪造时间）。
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// formatTimePtr 指针时间转 RFC3339；nil / 零值返回空串（不伪造时间）。
func formatTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return formatTime(*t)
}

// agentViewToRPC 领域视图 → RPC 视图。
func agentViewToRPC(v *agent.View) *manageapi.AgentView {
	if v == nil {
		return nil
	}
	return &manageapi.AgentView{
		Id:         int64(v.ID),
		AgentUuid:  v.AgentUUID,
		Name:       v.Hostname,
		Hostname:   v.Hostname,
		Ip:         v.IP,
		OsFamily:   v.OSFamily,
		Arch:       v.Arch,
		Status:     v.Status,
		Online:     v.Online == agentOnlineYes,
		LastSeenAt: formatTime(v.LastSeenAt),
		ProjectId:  int64(v.ProjectID),
		Version:    v.AgentVersion,
	}
}

// actionViewToRPC 命令执行记录 → RPC 视图。
func actionViewToRPC(a *command.ActionView) *manageapi.CommandActionView {
	if a == nil {
		return nil
	}
	return &manageapi.CommandActionView{
		Id:          int64(a.ID),
		CommandId:   int64(a.CommandID),
		CommandName: a.CommandTitle,
		AgentId:     int64(a.AgentID),
		BatchId:     a.BatchID,
		Status:      a.Status,
		ExitCode:    int32(a.ExitCode),
		Output:      a.Output,
		Error:       a.Error,
		CreatedAt:   formatTime(a.CreatedAt),
		FinishedAt:  formatTimePtr(a.FinishedAt),
	}
}

// repositoryViewToRPC 仓库视图 → RPC 视图。
func repositoryViewToRPC(v *repository.View) *manageapi.RepositoryView {
	if v == nil {
		return nil
	}
	return &manageapi.RepositoryView{
		Id:                int64(v.ID),
		ProjectId:         int64(v.ProjectID),
		Name:              v.Name,
		MirrorPath:        v.MirrorPath,
		PackageFormat:     v.PackageFormat,
		Enabled:           v.Status == model.RepositoryStatusEnabled,
		PublishedRevision: v.PublishedRevision,
		PackageCount:      int64(v.PackageCount),
	}
}

// repositoryTaskToRPC 仓库任务 → RPC 视图。
func repositoryTaskToRPC(t *repository.TaskView) *manageapi.RepositoryTaskView {
	if t == nil {
		return nil
	}
	return &manageapi.RepositoryTaskView{
		Id:           int64(t.ID),
		RepositoryId: int64(t.RepositoryID),
		TaskType:     t.Type,
		Status:       t.Status,
		Detail:       t.Summary,
		CreatedAt:    formatTime(t.CreatedAt),
		FinishedAt:   formatTime(t.FinishedAt),
	}
}
