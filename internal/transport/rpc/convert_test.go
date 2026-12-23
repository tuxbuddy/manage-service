package rpc

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/command"
	"github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestAgentViewToRPC 覆盖节点视图转换。
//
// 判据：
//   - 零值时间不伪造（last_seen_at 为空串）；
//   - 在线标记按领域层的字符串标记映射为 bool；
//   - nil 输入返回 nil（不 panic）。
func TestAgentViewToRPC(t *testing.T) {
	if got := agentViewToRPC(nil); got != nil {
		t.Fatalf("nil agent view must map to nil, got %+v", got)
	}
	view := &agent.View{
		ID:           7,
		AgentUUID:    "uuid-7",
		ProjectID:    3,
		Hostname:     "node-a",
		IP:           "10.0.0.7",
		OSFamily:     "debian",
		Arch:         "amd64",
		Status:       model.AgentStatusAllowed,
		Online:       model.AgentOnline,
		AgentVersion: "0.2.0",
	}
	got := agentViewToRPC(view)
	if got == nil {
		t.Fatal("agent view must map to rpc view")
	}
	if got.Id != 7 || got.AgentUuid != "uuid-7" || got.ProjectId != 3 {
		t.Fatalf("identity fields wrong: %+v", got)
	}
	if got.Hostname != "node-a" || got.Ip != "10.0.0.7" {
		t.Fatalf("host fields wrong: %+v", got)
	}
	if !got.Online {
		t.Fatal("online marker must map to true")
	}
	if got.Status != model.AgentStatusAllowed {
		t.Fatalf("status = %q, want %q", got.Status, model.AgentStatusAllowed)
	}
	if got.LastSeenAt != "" {
		t.Fatalf("zero last_seen_at must stay empty (no fabricated time), got %q", got.LastSeenAt)
	}
}

// TestAgentViewToRPCOffline 离线节点不得被映射为在线。
func TestAgentViewToRPCOffline(t *testing.T) {
	got := agentViewToRPC(&agent.View{ID: 1, Online: model.AgentOffline})
	if got.Online {
		t.Fatal("offline agent must map to online=false")
	}
}

// TestActionViewToRPC 覆盖命令执行记录转换（含指针时间字段）。
func TestActionViewToRPC(t *testing.T) {
	if got := actionViewToRPC(nil); got != nil {
		t.Fatalf("nil action view must map to nil, got %+v", got)
	}
	finished := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	got := actionViewToRPC(&command.ActionView{
		ID:           11,
		BatchID:      "batch-1",
		CommandID:    5,
		CommandTitle: "查看磁盘使用率",
		AgentID:      7,
		Status:       "success",
		ExitCode:     0,
		Output:       "ok",
		CreatedAt:    finished.Add(-time.Minute),
		FinishedAt:   &finished,
	})
	if got == nil {
		t.Fatal("action view must map to rpc view")
	}
	if got.Id != 11 || got.BatchId != "batch-1" || got.CommandId != 5 {
		t.Fatalf("identity fields wrong: %+v", got)
	}
	if got.CommandName != "查看磁盘使用率" {
		t.Fatalf("command name = %q", got.CommandName)
	}
	if got.Status != "success" || got.ExitCode != 0 {
		t.Fatalf("status/exit wrong: %+v", got)
	}
	if got.FinishedAt == "" {
		t.Fatal("finished_at must be rendered")
	}
	if got.CreatedAt == "" {
		t.Fatal("created_at must be rendered")
	}
}

// TestActionViewToRPCNilFinished 未终结记录不得伪造完成时间。
func TestActionViewToRPCNilFinished(t *testing.T) {
	got := actionViewToRPC(&command.ActionView{ID: 1, Status: "running"})
	if got.FinishedAt != "" {
		t.Fatalf("nil finished_at must stay empty, got %q", got.FinishedAt)
	}
}

// TestRepositoryViewToRPC 覆盖仓库视图转换。
func TestRepositoryViewToRPC(t *testing.T) {
	if got := repositoryViewToRPC(nil); got != nil {
		t.Fatalf("nil repository view must map to nil, got %+v", got)
	}
	got := repositoryViewToRPC(&repository.View{
		ID:                3,
		ProjectID:         2,
		Name:              "el9 基础软件",
		MirrorPath:        "el9/base",
		PackageFormat:     "rpm",
		Status:            model.RepositoryStatusEnabled,
		PackageCount:      42,
		PublishedRevision: "2026121401",
	})
	if got == nil {
		t.Fatal("repository view must map to rpc view")
	}
	if got.Id != 3 || got.ProjectId != 2 || got.PackageFormat != "rpm" {
		t.Fatalf("identity fields wrong: %+v", got)
	}
	if !got.Enabled {
		t.Fatal("enabled repository must map to enabled=true")
	}
	if got.PackageCount != 42 || got.PublishedRevision != "2026121401" {
		t.Fatalf("aggregate fields wrong: %+v", got)
	}
}

// TestRepositoryViewToRPCDisabled 停用仓库不得映射为启用。
func TestRepositoryViewToRPCDisabled(t *testing.T) {
	got := repositoryViewToRPC(&repository.View{ID: 1, Status: model.RepositoryStatusDisabled})
	if got.Enabled {
		t.Fatal("disabled repository must map to enabled=false")
	}
}

// TestToUint64Slice 非正数 ID 必须被丢弃（领域层不接受 0 号节点）。
func TestToUint64Slice(t *testing.T) {
	got := toUint64Slice([]int64{1, 0, -3, 5})
	if len(got) != 2 || got[0] != 1 || got[1] != 5 {
		t.Fatalf("got %v, want [1 5]", got)
	}
}

// TestFormatTime 零值时间不伪造。
func TestFormatTime(t *testing.T) {
	if got := formatTime(time.Time{}); got != "" {
		t.Fatalf("zero time must stay empty, got %q", got)
	}
	got := formatTime(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	if got != "2026-12-14T10:00:00Z" {
		t.Fatalf("got %q", got)
	}
}

// TestServiceOperator 服务身份必须是超管数据范围且名字非空；
// ctx 里有已认证主体时以主体为准（审计 = 已认证身份，issue #19 判据 4）。
func TestServiceOperator(t *testing.T) {
	ctx := context.Background()
	op := serviceOperator(ctx, "")
	if op.Username != "rpc-service" {
		t.Fatalf("username = %q, want rpc-service", op.Username)
	}
	if !op.IsSuperAdmin {
		t.Fatal("service operator must have super-admin data scope")
	}
	op2 := serviceOperator(ctx, "  fuxi-platform  ")
	if op2.Username != "fuxi-platform" {
		t.Fatalf("username = %q, want trimmed fuxi-platform", op2.Username)
	}
	// 已认证主体（svc:<name>）压过请求自报的 operator。
	principal := &model.User{Username: "svc:fuxi-platform", IsSuperAdmin: true}
	op3 := serviceOperator(authsvc.WithUser(ctx, principal), "claimed-by-caller")
	if op3.Username != "svc:fuxi-platform" {
		t.Fatalf("username = %q, want authenticated principal to win", op3.Username)
	}
}
