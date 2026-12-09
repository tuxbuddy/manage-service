package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestOpsTaskConvergesAfterLeaseTimeout 回归「已下发 → 租约超时」这条路径上的状态收敛。
//
// 修复前：ReapLeased 把 target 置为 timeout 后只返回计数，不返回任务 id，
// 因此没人刷新任务聚合状态；ReapUnclaimed 此时也找不到 pending target。
// 结果 target 全是 timeout、任务却永久停在 pending——控制台一直显示「等待执行」，
// 而清理接口只删终态，这类任务既不动也删不掉。
func TestOpsTaskConvergesAfterLeaseTimeout(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	task, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{"reason":"converge"}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// agent 领取后不回传，并把租约时间推到久远之前，模拟租约超时。
	pulled, err := svc.Pull(ctx, e.agent.ID, 10)
	if err != nil || len(pulled) == 0 {
		t.Fatalf("pull: %+v err %v", pulled, err)
	}
	long := time.Now().UTC().Add(-2 * time.Hour)
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", task.ID).
		Updates(map[string]any{"leased_at": long, "updated_at": long}).Error; err != nil {
		t.Fatalf("backdate lease: %v", err)
	}

	// 跑一次收割：target 转 timeout 的同时，任务状态必须收敛成终态。
	svc.ReapNow(ctx)
	view, err := svc.Get(ctx, e.admin, task.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.Targets[0].Status != model.OpsTargetTimeout {
		t.Fatalf("target status = %q, want timeout", view.Targets[0].Status)
	}
	if view.Status == model.OpsTaskPending || view.Status == model.OpsTaskRunning {
		t.Fatalf("task stayed %q with all targets terminal", view.Status)
	}
	if view.Status != model.OpsTaskFailed {
		t.Fatalf("task status = %q, want failed (no target succeeded)", view.Status)
	}
	if view.FinishedAt == nil {
		t.Fatal("finished_at not set")
	}
}

// TestOpsTaskHealsAlreadyStuckRow 覆盖存量脏数据自愈：
// 任务停在 pending、target 已全部 timeout 的历史记录，也应被收割器纠正。
func TestOpsTaskHealsAlreadyStuckRow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	task, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 直接把 target 改成 timeout，任务状态保持 pending，复刻线上脏数据形态。
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", task.ID).
		Updates(map[string]any{"status": model.OpsTargetTimeout}).Error; err != nil {
		t.Fatalf("mark target timeout: %v", err)
	}

	svc.ReapNow(ctx)
	view, err := svc.Get(ctx, e.admin, task.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.Status == model.OpsTaskPending {
		t.Fatal("stuck task was not healed")
	}
}
