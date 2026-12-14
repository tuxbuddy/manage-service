package dao

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestFinalizeAgentTargetsCoversInFlightAndIsolatesAgents 锁定「删节点收尾」的语义：
//   - pending（从未领取）→ timeout，原因说明节点已删除、不会执行；
//   - sent / running（已领取）→ unknown，节点可能已经跑过，重试前先对账；
//   - 已终态的行不动；别的节点的行绝不能被顺带改掉。
func TestFinalizeAgentTargetsCoversInFlightAndIsolatesAgents(t *testing.T) {
	repo := newOpsTestRepo(t)
	seedOpsTask(t, repo, 11)
	now := time.Now().UTC()

	seedOpsTarget(t, repo, 100, 11, model.OpsTargetPending, now)
	seedOpsTarget(t, repo, 101, 11, model.OpsTargetSent, now)
	seedOpsTarget(t, repo, 102, 11, model.OpsTargetRunning, now)
	seedOpsTarget(t, repo, 103, 11, model.OpsTargetSuccess, now)

	// 另一个节点的在途目标：不得被收尾。
	other := &model.OpsTaskTarget{ID: 104, TaskID: 11, AgentID: 2,
		Status: model.OpsTargetPending, CreatedAt: now}
	if err := repo.db.Create(other).Error; err != nil {
		t.Fatalf("seed other agent target: %v", err)
	}

	taskIDs, err := repo.FinalizeAgentTargets(context.Background(), 1, now)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if len(taskIDs) != 1 || taskIDs[0] != 11 {
		t.Fatalf("affected task ids = %v, want [11]", taskIDs)
	}

	load := func(id uint64) *model.OpsTaskTarget {
		t.Helper()
		var target model.OpsTaskTarget
		if err := repo.db.First(&target, id).Error; err != nil {
			t.Fatalf("load target %d: %v", id, err)
		}
		return &target
	}
	if got := load(100); got.Status != model.OpsTargetTimeout ||
		got.Message != FinalizeAgentTargetsTimeoutMessage || got.FinishedAt == nil {
		t.Fatalf("pending target = %+v, want timeout + 节点已删除 message", got)
	}
	for _, id := range []uint64{101, 102} {
		if got := load(id); got.Status != model.OpsTargetUnknown ||
			got.Message != FinalizeAgentTargetsUnknownMessage || got.FinishedAt == nil {
			t.Fatalf("leased target %d = %+v, want unknown + 对账 message", id, got)
		}
	}
	if got := load(103); got.Status != model.OpsTargetSuccess {
		t.Fatalf("terminal target mutated: %+v", got)
	}
	if got := load(104); got.Status != model.OpsTargetPending {
		t.Fatalf("other agent's target mutated: %+v", got)
	}
}
