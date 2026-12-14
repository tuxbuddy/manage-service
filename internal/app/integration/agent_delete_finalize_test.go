package integration

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestDeleteAgentFinalizesInFlightOpsTask 回归「删节点留下幽灵任务」：
//
// 43 环境任务 #605：目标节点（agent 452）被删除后，target 一直停在 pending，
// 11 分钟后才被 ReapUnclaimed 收敛成 timeout，原因写的是「节点未在超时内领取
// 任务（可能离线或未开启相关开关）」——节点早就不存在了，这句提示会把人引向
// 网络排查；而且任务永久停在列表里，点重试只会 404（agent not found）。
//
// 期望：删节点当轮就把在途 target 收尾成终态，任务聚合状态同步收敛（这里是
// 全部超时 → failed），原因写明「节点已删除」。
func TestDeleteAgentFinalizesInFlightOpsTask(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	task, err := svc.Create(ctx, e.admin, e.project.ID, "plugin_action",
		[]uint64{e.agent.ID}, json.RawMessage(`{"action":"list"}`))
	if err != nil {
		t.Fatalf("create ops task: %v", err)
	}
	if task.Status != model.OpsTaskPending {
		t.Fatalf("task status = %q, want pending", task.Status)
	}

	if err := agentsvc.NewService().DeleteFor(ctx, e.admin, e.agent.ID); err != nil {
		t.Fatalf("delete agent: %v", err)
	}

	view, err := svc.Get(ctx, e.admin, task.ID)
	if err != nil {
		t.Fatalf("get ops task: %v", err)
	}
	if len(view.Targets) != 1 {
		t.Fatalf("targets = %d, want 1", len(view.Targets))
	}
	target := view.Targets[0]
	if target.Status != model.OpsTargetTimeout {
		t.Fatalf("target status = %q, want timeout (never leased)", target.Status)
	}
	if !strings.Contains(target.Message, "节点已删除") {
		t.Fatalf("target message = %q, want 节点已删除", target.Message)
	}
	// 节点记录已删：视图必须给出显式标记，前端才好显示「节点已删除」，
	// 而不是留一个空白主机名让人以为是加载失败。
	if !target.AgentMissing {
		t.Fatalf("target agent_missing = false, want true for deleted agent")
	}
	if view.Status != model.OpsTaskFailed {
		t.Fatalf("task status = %q, want failed", view.Status)
	}
	if view.FinishedAt == nil {
		t.Fatal("task finished_at not set: 任务会永远挂在在途列表里")
	}
}

// TestDeleteAgentFinalizesInFlightCommands 命令域同理：pending 命令收敛为
// timeout（从未下发、无副作用），已被领取的命令收敛为 unknown（可能有副作用）。
func TestDeleteAgentFinalizesInFlightCommands(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := commandsvc.NewService()

	cmd, err := svc.Create(ctx, e.admin, e.project.ID, commandsvc.CreateInput{
		Title: "uname", Content: "uname -r",
	})
	if err != nil {
		t.Fatalf("create command: %v", err)
	}
	actions, err := svc.Run(ctx, e.admin, e.project.ID, cmd.ID, []uint64{e.agent.ID}, nil)
	if err != nil || len(actions) != 1 {
		t.Fatalf("run: %+v err %v", actions, err)
	}
	// 第二条记录模拟「已被领取」：agent 拉取后不再回传。
	if _, err := svc.PullAgentTasks(ctx, e.agent.ID, 5); err != nil {
		t.Fatalf("pull: %v", err)
	}
	extra, err := svc.Run(ctx, e.admin, e.project.ID, cmd.ID, []uint64{e.agent.ID}, nil)
	if err != nil || len(extra) != 1 {
		t.Fatalf("run extra: %+v err %v", extra, err)
	}

	if err := agentsvc.NewService().DeleteFor(ctx, e.admin, e.agent.ID); err != nil {
		t.Fatalf("delete agent: %v", err)
	}

	leased, err := svc.GetAction(ctx, e.admin, actions[0].ID)
	if err != nil {
		t.Fatalf("get leased action: %v", err)
	}
	if leased.Status != model.CommandActionUnknown {
		t.Fatalf("leased action status = %q, want unknown", leased.Status)
	}
	if !strings.Contains(leased.Error, "节点已删除") {
		t.Fatalf("leased action error = %q", leased.Error)
	}
	pending, err := svc.GetAction(ctx, e.admin, extra[0].ID)
	if err != nil {
		t.Fatalf("get pending action: %v", err)
	}
	if pending.Status != model.CommandActionTimeout {
		t.Fatalf("pending action status = %q, want timeout", pending.Status)
	}
	if !strings.Contains(pending.Error, "节点已删除") {
		t.Fatalf("pending action error = %q", pending.Error)
	}
}
