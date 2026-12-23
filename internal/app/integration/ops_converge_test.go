package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	tasksvc "github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestOpsTaskConvergesAfterLeaseTimeout 回归「已下发 → 租约超时」这条路径上的状态收敛。
//
// 修复前：ReapLeased 把 target 置为 timeout 后只返回计数，不返回任务 id，
// 因此没人刷新任务聚合状态；ReapUnclaimed 此时也找不到 pending target。
// 结果 target 全是 timeout、任务却永久停在 pending——控制台一直显示「等待执行」，
// 而清理接口只删终态，这类任务既不动也删不掉。
//
// issue #3 语义更新：已下发/执行中的 target 租约超时落 unknown（节点可能
// 已执行并产生副作用，控制面只是丢了回执），任务聚合状态同样落 unknown
// （「待对账」而不是「失败」）；未领取型超时（pending → timeout）语义不变。
func TestOpsTaskConvergesAfterLeaseTimeout(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	opsTask, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{"reason":"converge"}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if opsTask.AttemptID != 1 {
		t.Fatalf("attempt = %d, want 1", opsTask.AttemptID)
	}
	// agent 领取后不回传，并把租约时间推到久远之前，模拟租约超时。
	pulled, err := svc.Pull(ctx, e.agent.ID, 10)
	if err != nil || len(pulled) == 0 {
		t.Fatalf("pull: %+v err %v", pulled, err)
	}
	if pulled[0].AttemptID != 1 {
		t.Fatalf("agent task attempt = %d, want 1", pulled[0].AttemptID)
	}
	long := time.Now().UTC().Add(-2 * time.Hour)
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", opsTask.ID).
		Updates(map[string]any{"leased_at": long, "updated_at": long}).Error; err != nil {
		t.Fatalf("backdate lease: %v", err)
	}

	// 跑一次收割：target 转 unknown 的同时，任务状态必须收敛成待对账终态。
	svc.ReapNow(ctx)
	view, err := svc.Get(ctx, e.admin, opsTask.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.Targets[0].Status != model.OpsTargetUnknown {
		t.Fatalf("target status = %q, want unknown (node may have executed)", view.Targets[0].Status)
	}
	if view.Status == model.OpsTaskPending || view.Status == model.OpsTaskRunning {
		t.Fatalf("task stayed %q with all targets terminal", view.Status)
	}
	if view.Status != model.OpsTaskUnknown {
		t.Fatalf("task status = %q, want unknown (awaiting reconcile)", view.Status)
	}
	if view.FinishedAt == nil {
		t.Fatal("finished_at not set")
	}
}

// TestControlPlaneTimeoutReconcilesToSucceeded（issue #3 验收第 2 条核心回归）：
// 「控制面超时但节点已执行成功」——控制面收割后 target/任务落 unknown，
// 显式对账（fake 节点状态查询返回已完成）收敛为 success 而非 timeout；
// 后续 Retry 无需重放（全部目标已收敛）。
func TestControlPlaneTimeoutReconcilesToSucceeded(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	opsTask, err := svc.Create(ctx, e.admin, e.project.ID, "package_install",
		[]uint64{e.agent.ID}, json.RawMessage(`{"package":"demo-1.0"}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc.Pull(ctx, e.agent.ID, 10); err != nil {
		t.Fatalf("pull: %v", err)
	}
	// 节点实际已执行成功（副作用已发生），但回传在控制面超时之后才到：
	// 先把租约推到久远之前并收割（控制面视角超时），再模拟节点的迟到成功回传。
	long := time.Now().UTC().Add(-2 * time.Hour)
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", opsTask.ID).
		Updates(map[string]any{"leased_at": long, "updated_at": long}).Error; err != nil {
		t.Fatalf("backdate lease: %v", err)
	}
	svc.ReapNow(ctx)
	if view, _ := svc.Get(ctx, e.admin, opsTask.ID); view.Status != model.OpsTaskUnknown {
		t.Fatalf("after reap status = %q, want unknown", view.Status)
	}
	// 迟到成功回传：unknown 目标接受真实结果并收敛（不丢回执）。
	mid, err := svc.Get(ctx, e.admin, opsTask.ID)
	if err != nil || len(mid.Targets) == 0 {
		t.Fatalf("get mid view: %v", err)
	}
	if err := svc.Report(ctx, e.agent.ID, mid.Targets[0].ID,
		model.OpsTargetSuccess, "done", json.RawMessage(`{"installed":true}`)); err != nil {
		t.Fatalf("late report: %v", err)
	}
	view, err := svc.Get(ctx, e.admin, opsTask.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.Targets[0].Status != model.OpsTargetSuccess {
		t.Fatalf("target after late report = %q, want success", view.Targets[0].Status)
	}
	if view.Status != model.OpsTaskSuccess {
		t.Fatalf("task after late report = %q, want success", view.Status)
	}

	// 第二形态：控制面超时后无迟到回传，靠显式对账（fake 节点状态查询）收敛。
	task2, err := svc.Create(ctx, e.admin, e.project.ID, "package_install",
		[]uint64{e.agent.ID}, json.RawMessage(`{"package":"demo-2.0"}`))
	if err != nil {
		t.Fatalf("create #2: %v", err)
	}
	if _, err := svc.Pull(ctx, e.agent.ID, 10); err != nil {
		t.Fatalf("pull #2: %v", err)
	}
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", task2.ID).
		Updates(map[string]any{"leased_at": long, "updated_at": long}).Error; err != nil {
		t.Fatalf("backdate lease #2: %v", err)
	}
	svc.ReapNow(ctx)

	// fake 节点状态查询：节点侧真实状态 = 已执行成功（副作用已发生）。
	reconciled := false
	svc.NodeStateQuerier = func(ctx context.Context, agentID, taskID, targetID uint64) (tasksvc.NodeState, error) {
		reconciled = true
		return tasksvc.NodeState{State: tasksvc.StateSucceeded,
			Detail: "fake node state: executed ok"}, nil
	}
	view2, err := svc.Reconcile(ctx, e.admin, task2.ID)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !reconciled {
		t.Fatal("node state querier was not invoked")
	}
	if view2.Targets[0].Status != model.OpsTargetSuccess {
		t.Fatalf("target after reconcile = %q, want success", view2.Targets[0].Status)
	}
	if view2.Status != model.OpsTaskSuccess {
		t.Fatalf("task after reconcile = %q, want success (not timeout/failed)", view2.Status)
	}

	// 重试路径的强制对账：目标已在对账中全部收敛（无 failed/unknown 残留），
	// Retry 不重放、不建新任务——盲目重放正是 issue #3 要禁止的重复变更来源。
	_, beforeTotal, _, _, _ := svc.List(ctx, e.admin, e.project.ID, 1, 100, "", "package_install", 0)
	retryView, retryErr := svc.Retry(ctx, e.admin, task2.ID)
	if retryErr == nil && retryView.ID != task2.ID {
		t.Fatalf("retry created task %d, want converge-in-place (no replay)", retryView.ID)
	}
	_, afterTotal, _, _, _ := svc.List(ctx, e.admin, e.project.ID, 1, 100, "", "package_install", 0)
	if afterTotal != beforeTotal {
		t.Fatalf("task count %d -> %d, retry should not create tasks when all targets converged",
			beforeTotal, afterTotal)
	}
	if retryErr == nil && retryView.Status != model.OpsTaskSuccess {
		t.Fatalf("retry view status = %q, want success", retryView.Status)
	}

	// 对账后仍无法确认时不得重放，明确失败后才允许发起递增 attempt 的重试。
	svc.NodeStateQuerier = func(ctx context.Context, agentID, taskID, targetID uint64) (tasksvc.NodeState, error) {
		return tasksvc.NodeState{State: tasksvc.StateUnknown, Detail: "fake: cannot confirm"}, nil
	}
	task3, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{"reason":"retry-after-unknown"}`))
	if err != nil {
		t.Fatalf("create #3: %v", err)
	}
	if _, err := svc.Pull(ctx, e.agent.ID, 10); err != nil {
		t.Fatalf("pull #3: %v", err)
	}
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", task3.ID).
		Updates(map[string]any{"leased_at": long, "updated_at": long}).Error; err != nil {
		t.Fatalf("backdate lease #3: %v", err)
	}
	svc.ReapNow(ctx)
	if _, err := svc.Retry(ctx, e.admin, task3.ID); err == nil {
		t.Fatal("unconfirmed target must not be retried")
	}
	if items, err := svc.Pull(ctx, e.agent.ID, 10); err != nil || len(items) != 0 {
		t.Fatalf("unexpected replay: %+v err %v", items, err)
	}
	svc.NodeStateQuerier = func(context.Context, uint64, uint64, uint64) (tasksvc.NodeState, error) {
		return tasksvc.NodeState{State: tasksvc.StateFailed}, nil
	}
	retry3, retryErr3 := svc.Retry(ctx, e.admin, task3.ID)
	if retryErr3 != nil {
		t.Fatalf("retry #3: %v", retryErr3)
	}
	if retry3.AttemptID != 2 {
		t.Fatalf("retry attempt = %d, want 2 (attempt chain increments)", retry3.AttemptID)
	}
	pulled3, err := svc.Pull(ctx, e.agent.ID, 10)
	if err != nil || len(pulled3) == 0 {
		t.Fatalf("pull #3 after retry: %+v err %v", pulled3, err)
	}
	if pulled3[0].AttemptID != 2 {
		t.Fatalf("agent task attempt #3 = %d, want 2", pulled3[0].AttemptID)
	}
}

// TestOpsTaskHealsAlreadyStuckRow 覆盖存量脏数据自愈：
// 任务停在 pending、target 已全部 timeout 的历史记录，也应被收割器纠正。
func TestOpsTaskHealsAlreadyStuckRow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	opsTask, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 直接把 target 改成 timeout，任务状态保持 pending，复刻线上脏数据形态。
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", opsTask.ID).
		Updates(map[string]any{"status": model.OpsTargetTimeout}).Error; err != nil {
		t.Fatalf("mark target timeout: %v", err)
	}

	svc.ReapNow(ctx)
	view, err := svc.Get(ctx, e.admin, opsTask.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.Status == model.OpsTaskPending {
		t.Fatal("stuck task was not healed")
	}
}

// 已领取的目标对账返回 running，或查询期间回执先到，均不得创建第二条任务。
func TestRetryPreservesActiveAndLateResults(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()
	for _, tc := range []struct {
		name, node, expected string
		late                 bool
	}{
		{"no node query", "", model.OpsTaskUnknown, false},
		{"still running", tasksvc.StateRunning, model.OpsTaskRunning, false},
		{"leased", tasksvc.StateLeased, model.OpsTaskRunning, false},
		{"late success", tasksvc.StateFailed, model.OpsTaskSuccess, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID}, json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			items, err := svc.Pull(ctx, e.agent.ID, 10)
			if err != nil || len(items) != 1 {
				t.Fatalf("pull: %+v, %v", items, err)
			}
			stale := time.Now().UTC().Add(-2 * time.Hour)
			if err := db.GetDB().Model(&model.OpsTaskTarget{}).Where("id = ?", items[0].TargetID).
				Updates(map[string]any{"leased_at": stale, "updated_at": stale}).Error; err != nil {
				t.Fatal(err)
			}
			svc.ReapNow(ctx)
			svc.NodeStateQuerier = nil
			if tc.node != "" {
				svc.NodeStateQuerier = func(ctx context.Context, agentID, taskID, targetID uint64) (tasksvc.NodeState, error) {
					if tc.late {
						if err := svc.Report(ctx, agentID, targetID, model.OpsTargetSuccess, "done", nil); err != nil {
							t.Fatal(err)
						}
					}
					return tasksvc.NodeState{State: tc.node}, nil
				}
			}
			retry, err := svc.Retry(ctx, e.admin, original.ID)
			if err == nil && (retry.ID != original.ID || !tc.late) {
				t.Fatalf("unexpected retry: %+v", retry)
			}
			svc.ReapNow(ctx)
			view, err := svc.Get(ctx, e.admin, original.ID)
			if err != nil || view.Status != tc.expected || view.Targets[0].Status != tc.expected {
				t.Fatalf("original after retry: %+v, %v", view, err)
			}
			if tc.expected == model.OpsTaskRunning {
				if view.FinishedAt != nil || view.Targets[0].FinishedAt != nil {
					t.Fatal("running task still marked finished")
				}
				state, err := svc.QueryNodeState(ctx, tasksvc.TaskItem{Domain: tasksvc.DomainOps, TaskID: original.ID})
				if err != nil || state.State != tasksvc.StateRunning {
					t.Fatalf("reconciled state: %+v, %v", state, err)
				}
			}
			if again, err := svc.Pull(ctx, e.agent.ID, 10); err != nil || len(again) != 0 {
				t.Fatalf("unexpected replay: %+v, %v", again, err)
			}
		})
	}
}

// 对账多台主机时，等最后一个节点响应的过程中，先前节点可能已经上报成功。
func TestRetryOnlyConfirmedTargetsAfterAllQueries(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()
	ids := []uint64{e.agent.ID}
	for _, name := range []string{"node-2", "node-3"} {
		agent := &model.Agent{ProjectID: e.project.ID, Hostname: name, AgentUUID: name,
			Status: model.AgentStatusAllowed, AgentInstalled: true}
		if err := db.GetDB().Create(agent).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, agent.ID)
	}
	original, err := svc.Create(ctx, e.admin, e.project.ID, "restart", ids, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).Where("task_id = ?", original.ID).
		Update("status", model.OpsTargetUnknown).Error; err != nil {
		t.Fatal(err)
	}
	svc.NodeStateQuerier = func(context.Context, uint64, uint64, uint64) (tasksvc.NodeState, error) {
		return tasksvc.NodeState{}, context.DeadlineExceeded
	}
	if _, err := svc.Retry(ctx, e.admin, original.ID); err == nil {
		t.Fatal("node query failure allowed a retry")
	}
	var firstAgent, firstTarget, failedAgent uint64
	svc.NodeStateQuerier = func(ctx context.Context, agentID, taskID, targetID uint64) (tasksvc.NodeState, error) {
		switch {
		case firstTarget == 0:
			firstAgent, firstTarget = agentID, targetID
		case failedAgent == 0:
			failedAgent = agentID
			if err := svc.Report(ctx, firstAgent, firstTarget, model.OpsTargetSuccess, "done", nil); err != nil {
				t.Fatal(err)
			}
		default:
			return tasksvc.NodeState{State: tasksvc.StateUnknown}, nil
		}
		return tasksvc.NodeState{State: tasksvc.StateFailed}, nil
	}
	retry, err := svc.Retry(ctx, e.admin, original.ID)
	if err != nil || len(retry.Targets) != 1 || retry.Targets[0].AgentID != failedAgent || retry.AttemptID != 2 {
		t.Fatalf("only the confirmed failed node should retry: %+v, %v", retry, err)
	}
}
