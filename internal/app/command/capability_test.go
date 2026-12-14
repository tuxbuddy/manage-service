package command

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestAgentSupportsCommandTasks 版本下限判据（issue #62）：
// 老版本拒绝、新版本与构建后缀放行、无版本信号 fail-open、数字段按值比较。
func TestAgentSupportsCommandTasks(t *testing.T) {
	cases := []struct {
		version string
		want    bool
	}{
		// 实测不领取命令任务的版本（issue #62 环境）。
		{"0.1.1", false},
		{"0.2.1", false},
		{"v0.1.1", false},
		// 下限与线上正常领取的版本串形态。
		{"0.2.2", true},
		{"0.2.2-srctags", true}, // 构建后缀不参与比较（否则被误判为预发布而拒）
		{"0.2.5-srctags", true},
		{"0.3.0", true},
		{"1.0.0", true},
		// 数字段按值比较，不是字典序（0.2.10 > 0.2.2）。
		{"0.2.10", true},
		{"0.10.0", true},
		// 无版本信号（开发构建 / 手工导入未上报）fail-open。
		{"", true},
		{"dev", true},
		{"unknown", true},
	}
	for _, tc := range cases {
		if got := agentSupportsCommandTasks(tc.version); got != tc.want {
			t.Errorf("agentSupportsCommandTasks(%q) = %v, want %v", tc.version, got, tc.want)
		}
	}
}

// TestRunRejectsOldAgentCapability 下发前能力门禁：老版本 agent 直接拒绝、
// 不产生 pending 记录（issue #62 判据 1）；错误带版本要求，可读。
func TestRunRejectsOldAgentCapability(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "磁盘使用率", Content: "df -h",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 造一台老版本「在线」节点（与 issue 环境一致：status=allowed、心跳新鲜）。
	now := time.Now().UTC()
	old := &model.Agent{
		AgentUUID: "uuid-old-agent", ProjectID: env.projectID, Hostname: "kylin-v11-host181",
		IP: "10.0.0.99", Status: model.AgentStatusAllowed, AgentInstalled: true,
		AgentVersion: "0.2.1", RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, old); err != nil {
		t.Fatalf("create old agent: %v", err)
	}

	_, err = env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{old.ID}, nil)
	if err == nil {
		t.Fatal("dispatch to old-version agent accepted")
	}
	message := err.Error()
	if !strings.Contains(message, "0.2.1") || !strings.Contains(message, "0.2.2") {
		t.Fatalf("error should state current and required version: %s", message)
	}
	// 拒绝不落库：无 pending 记录。
	rows, total, _, _, listErr := env.svc.ListActions(ctx, env.alice, env.projectID, ActionFilter{})
	if listErr != nil {
		t.Fatalf("list actions: %v", listErr)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("rejected dispatch created records: total=%d rows=%d", total, len(rows))
	}

	// 新版本节点照常下发（对照组）。
	newAgent := &model.Agent{
		AgentUUID: "uuid-new-agent", ProjectID: env.projectID, Hostname: "ubuntu-2404-k3s-master01",
		IP: "10.0.0.98", Status: model.AgentStatusAllowed, AgentInstalled: true,
		AgentVersion: "0.2.5-srctags", RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, newAgent); err != nil {
		t.Fatalf("create new agent: %v", err)
	}
	actions, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{newAgent.ID}, nil)
	if err != nil {
		t.Fatalf("run on new agent: %v", err)
	}
	if len(actions) != 1 || actions[0].Status != model.CommandActionPending {
		t.Fatalf("unexpected actions: %+v", actions)
	}

	// 边界：混合批次里任一老版本节点整批拒绝（与 blocked/越权同口径）。
	if _, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID,
		[]uint64{newAgent.ID, old.ID}, nil); err == nil {
		t.Fatal("mixed batch with old agent accepted")
	}
}
