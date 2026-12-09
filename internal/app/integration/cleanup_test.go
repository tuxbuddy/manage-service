package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestCommandActionCleanupKeepsInFlight 覆盖执行记录清理的安全语义：
// 只删终态、在途（pending/running）不受影响、dry-run 不落盘、时间过滤生效。
//
// 背景：这两个域此前没有任何删除接口，深测产生的执行记录只能留在库里；
// 新增清理接口时必须保证「在途记录不可删」，否则 agent 回传会落空。
func TestCommandActionCleanupKeepsInFlight(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := commandsvc.NewService()

	cmd, err := svc.Create(ctx, e.admin, e.project.ID, commandsvc.CreateInput{
		Title: "cleanup-probe", Content: "echo {w}",
		Params: []commandsvc.Param{{Name: "w", Type: commandsvc.ParamTypeInput, Required: true}},
	})
	if err != nil {
		t.Fatalf("create command: %v", err)
	}
	actions, err := svc.Run(ctx, e.admin, e.project.ID, cmd.ID, []uint64{e.agent.ID},
		map[string]string{"w": "x"})
	if err != nil || len(actions) != 1 {
		t.Fatalf("run: %+v err %v", actions, err)
	}
	pendingID := actions[0].ID

	// 再造一条已终结的记录（second run + 回传 success）。
	more, err := svc.Run(ctx, e.admin, e.project.ID, cmd.ID, []uint64{e.agent.ID},
		map[string]string{"w": "y"})
	if err != nil || len(more) != 1 {
		t.Fatalf("run second: %+v err %v", more, err)
	}
	pulled, err := svc.PullAgentTasks(ctx, e.agent.ID, 5)
	if err != nil || len(pulled) == 0 {
		t.Fatalf("pull: %+v err %v", pulled, err)
	}
	if err := svc.ReportAgentTask(ctx, e.agent.ID, more[0].ID, commandsvc.ReportInput{
		Status: model.CommandActionSuccess, ExitCode: 0, Output: "ok\n",
		StartedAt: time.Now().Unix(), FinishedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("report: %v", err)
	}

	// dry-run：命中 1 条（只有终态那条），但不删除。
	dry, err := svc.Cleanup(ctx, e.admin, e.project.ID, commandsvc.CleanupInput{DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Matched != 1 || dry.Deleted != 0 {
		t.Fatalf("dry run = %+v, want matched 1 deleted 0", dry)
	}
	if _, err := svc.GetAction(ctx, e.admin, more[0].ID); err != nil {
		t.Fatalf("dry run deleted the record: %v", err)
	}

	// 真删：只删终态，pending 记录必须留下。
	real, err := svc.Cleanup(ctx, e.admin, e.project.ID, commandsvc.CleanupInput{DryRun: false})
	if err != nil || real.Deleted != 1 {
		t.Fatalf("cleanup = %+v err %v", real, err)
	}
	if _, err := svc.GetAction(ctx, e.admin, more[0].ID); err == nil {
		t.Fatal("finished record was not deleted")
	}
	if _, err := svc.GetAction(ctx, e.admin, pendingID); err != nil {
		t.Fatalf("in-flight record was deleted: %v", err)
	}

	// 再清一次命中 0，接口幂等。
	again, err := svc.Cleanup(ctx, e.admin, e.project.ID, commandsvc.CleanupInput{DryRun: false})
	if err != nil || again.Matched != 0 || again.Deleted != 0 {
		t.Fatalf("second cleanup = %+v err %v", again, err)
	}

	// 非终态状态不可作为清理条件。
	if _, err := svc.Cleanup(ctx, e.admin, e.project.ID, commandsvc.CleanupInput{
		Statuses: []string{model.CommandActionPending}, DryRun: true,
	}); err == nil {
		t.Fatal("pending status accepted as cleanup filter")
	}

	// 时间过滤：before 早于全部记录时命中 0。
	past := time.Now().UTC().Add(-24 * time.Hour)
	before, err := svc.Cleanup(ctx, e.admin, e.project.ID, commandsvc.CleanupInput{
		Before: &past, DryRun: true,
	})
	if err != nil || before.Matched != 0 {
		t.Fatalf("before filter = %+v err %v", before, err)
	}
}

// TestCommandActionResultCannotBeCleanedBy outsider 覆盖清理权限：非管理员被拒。
func TestCommandActionCleanupRequiresAdmin(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := authsvc.NewService().CreateUser(ctx, e.admin, authsvc.CreateUserInput{
		Username: "cleanup-outsider", Password: "Cleanup@12345", DisplayName: "outsider",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	outsider, err := dao.NewUserRepository().GetByUsername(ctx, "cleanup-outsider")
	if err != nil {
		t.Fatalf("load user: %v", err)
	}
	if _, err := commandsvc.NewService().Cleanup(ctx, outsider, e.project.ID,
		commandsvc.CleanupInput{DryRun: true}); err == nil {
		t.Fatal("non-member cleaned command actions")
	}
	if _, _, _, err := opssvc.NewService().Cleanup(ctx, outsider, e.project.ID, nil, nil, true); err == nil {
		t.Fatal("non-member cleaned ops tasks")
	}
	// 项目管理员（admin 是超管，走 GlobalRole）可以 dry-run。
	if _, err := commandsvc.NewService().Cleanup(ctx, e.admin, e.project.ID,
		commandsvc.CleanupInput{DryRun: true}); err != nil {
		t.Fatalf("admin dry run: %v", err)
	}
}

// TestOpsTaskCleanupCascadesTargets 覆盖运维任务清理：终态任务连 target 一起删，
// 在途任务与其它项目数据不受影响。
func TestOpsTaskCleanupCascadesTargets(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	done, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{"reason":"cleanup"}`))
	if err != nil {
		t.Fatalf("create done task: %v", err)
	}
	pending, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("create pending task: %v", err)
	}
	// 把 done 任务收敛为 success。
	pulled, err := svc.Pull(ctx, e.agent.ID, 10)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	var doneTarget uint64
	for _, task := range pulled {
		if task.TaskID == done.ID {
			doneTarget = task.TargetID
		}
	}
	if doneTarget == 0 {
		t.Fatalf("done task target not pulled: %+v", pulled)
	}
	if err := svc.Report(ctx, e.agent.ID, doneTarget, "success", "ok", nil); err != nil {
		t.Fatalf("report: %v", err)
	}
	view, err := svc.Get(ctx, e.admin, done.ID)
	if err != nil || view.Status != model.OpsTaskSuccess {
		t.Fatalf("done task status = %+v err %v", view, err)
	}

	dryMatched, dryDeleted, _, err := svc.Cleanup(ctx, e.admin, e.project.ID, nil, nil, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dryMatched != 1 || dryDeleted != 0 {
		t.Fatalf("dry run matched=%d deleted=%d, want 1/0", dryMatched, dryDeleted)
	}

	matched, deleted, _, err := svc.Cleanup(ctx, e.admin, e.project.ID, nil, nil, false)
	if err != nil || matched != 1 || deleted != 1 {
		t.Fatalf("cleanup matched=%d deleted=%d err %v", matched, deleted, err)
	}
	if _, err := svc.Get(ctx, e.admin, done.ID); err == nil {
		t.Fatal("finished task not deleted")
	}
	if _, err := svc.Get(ctx, e.admin, pending.ID); err != nil {
		t.Fatalf("in-flight task was deleted: %v", err)
	}
	// target 应随任务一并删除，不留孤儿；在途任务的 target 必须还在。
	var orphans int64
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", done.ID).Count(&orphans).Error; err != nil {
		t.Fatalf("count orphan targets: %v", err)
	}
	if orphans != 0 {
		t.Fatalf("finished task left %d orphan targets", orphans)
	}
	alive, err := svc.Get(ctx, e.admin, pending.ID)
	if err != nil || len(alive.Targets) == 0 {
		t.Fatalf("pending task targets lost: %+v err %v", alive, err)
	}
}
