package integration

import (
	"context"
	"encoding/json"
	"testing"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestOpsTaskListExposesFailureReason 覆盖列表里的任务级失败原因。
//
// 修复前列表只有「失败」二字，用户必须逐条进详情；节点回了空消息时详情也没有任何说明。
func TestOpsTaskListExposesFailureReason(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	// 1) 节点回了具体消息 → 列表原因就是该消息。
	withMsg, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	pulled, err := svc.Pull(ctx, e.agent.ID, 10)
	if err != nil || len(pulled) == 0 {
		t.Fatalf("pull: %+v err %v", pulled, err)
	}
	var target uint64
	for _, task := range pulled {
		if task.TaskID == withMsg.ID {
			target = task.TargetID
		}
	}
	if target == 0 {
		t.Fatalf("target not pulled: %+v", pulled)
	}
	if err := svc.Report(ctx, e.agent.ID, target, "failed",
		"restart is disabled by control_plane.allow_restart", nil); err != nil {
		t.Fatalf("report: %v", err)
	}

	// 2) 节点回了空消息 → 按状态兜底，不能出现「失败但原因为空」。
	noMsg, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if err := db.GetDB().Model(&model.OpsTaskTarget{}).
		Where("task_id = ?", noMsg.ID).
		Updates(map[string]any{"status": model.OpsTargetFailed, "message": ""}).Error; err != nil {
		t.Fatalf("mark target: %v", err)
	}
	if err := db.GetDB().Model(&model.OpsTask{}).
		Where("id = ?", noMsg.ID).
		Updates(map[string]any{"status": model.OpsTaskFailed}).Error; err != nil {
		t.Fatalf("mark task: %v", err)
	}

	views, _, _, _, err := svc.List(ctx, e.admin, e.project.ID, 1, 50, "", "", 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	reasons := map[uint64]string{}
	for _, view := range views {
		reasons[view.ID] = view.Reason
	}
	if got := reasons[withMsg.ID]; got != "restart is disabled by control_plane.allow_restart" {
		t.Fatalf("reason = %q, want the agent message", got)
	}
	if got := reasons[noMsg.ID]; got != "节点未返回失败原因" {
		t.Fatalf("fallback reason = %q, want 节点未返回失败原因", got)
	}
}
