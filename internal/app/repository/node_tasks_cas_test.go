package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// seedNodeTaskEnv 建仓库 + 上游源 + 远程节点，并入队一个远程 sync 任务。
func seedNodeTaskEnv(t *testing.T, svc *Service, admin *model.User, projectID uint64) (*View, *model.RepositoryStorageNode, uint64) {
	t.Helper()
	ctx := context.Background()
	repo, err := svc.Create(ctx, admin, projectID, CreateInput{
		Name: "node-task-cas", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/node-task-cas",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	if _, err := svc.CreateSource(ctx, admin, repo.ID, "upstream", "https://example.com/repo"); err != nil {
		t.Fatalf("create source: %v", err)
	}
	node, err := svc.CreateStorageNode(ctx, admin, projectID, StorageNodeInput{
		Name: "node-cas", Kind: "remote", BaseURL: "http://127.0.0.1:19090",
	})
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	task, err := svc.SyncRemote(ctx, admin, repo.ID, node.ID)
	if err != nil {
		t.Fatalf("enqueue remote sync: %v", err)
	}
	return repo, node, task.ID
}

// TestCommitNodeTaskAfterCancelDoesNotRevive 任务被用户取消后，迟到的 worker
// 成功上报必须被拒绝，节点任务与父任务都保持 canceled。
func TestCommitNodeTaskAfterCancelDoesNotRevive(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()
	repo, node, taskID := seedNodeTaskEnv(t, svc, admin, projectID)
	claimed, err := svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v err %v", claimed, err)
	}
	if _, err := svc.CancelTask(ctx, admin, repo.ID, taskID); err != nil {
		t.Fatalf("cancel task: %v", err)
	}
	if _, err := svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "success", "ok", "{}"); err == nil {
		t.Fatal("late commit after cancel succeeded")
	} else if !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("late commit error = %v, want canceled", err)
	}
	nodeTask, err := dao.NewNodeTaskRepository().Get(ctx, node.ID, claimed[0].ID)
	if err != nil {
		t.Fatalf("load node task: %v", err)
	}
	if nodeTask.Status != model.NodeTaskCanceled {
		t.Fatalf("node task status = %q, want %q", nodeTask.Status, model.NodeTaskCanceled)
	}
	parent, err := dao.NewTaskRepository().GetByID(ctx, taskID)
	if err != nil {
		t.Fatalf("load parent task: %v", err)
	}
	if parent.Status != model.TaskStatusCanceled {
		t.Fatalf("parent task status = %q, want %q", parent.Status, model.TaskStatusCanceled)
	}
}

// TestStaleNodeTaskCommitRejectedAfterLeaseRequeue 租约过期被回收重新入队后，
// 旧执行者的迟到上报不得完成任务；重新领取后才允许完成，且已完成任务不可再取消。
func TestStaleNodeTaskCommitRejectedAfterLeaseRequeue(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()
	repo, node, taskID := seedNodeTaskEnv(t, svc, admin, projectID)
	claimed, err := svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v err %v", claimed, err)
	}
	if err := db.GetDB().Model(&model.RepositoryNodeTask{}).Where("id = ?", claimed[0].ID).
		Update("lease_until", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := dao.NewNodeTaskRepository().RequeueExpired(ctx); err != nil {
		t.Fatalf("requeue expired: %v", err)
	}
	if _, err := svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "success", "stale", "{}"); err == nil {
		t.Fatal("stale commit after requeue succeeded")
	} else if !strings.Contains(err.Error(), "not running") {
		t.Fatalf("stale commit error = %v, want not running", err)
	}
	nodeTask, err := dao.NewNodeTaskRepository().Get(ctx, node.ID, claimed[0].ID)
	if err != nil {
		t.Fatalf("load node task: %v", err)
	}
	if nodeTask.Status != model.NodeTaskPending {
		t.Fatalf("node task status = %q, want pending", nodeTask.Status)
	}

	reclaimed, err := svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(reclaimed) != 1 {
		t.Fatalf("reclaim = %+v err %v", reclaimed, err)
	}
	committed, err := svc.CommitNodeTask(ctx, node.ID, reclaimed[0].ID, "success", "ok", "{}")
	if err != nil || committed.Status != model.TaskStatusSuccess {
		t.Fatalf("commit after reclaim = %+v err %v", committed, err)
	}
	// 已完成任务不可再被取消改写成 canceled。
	if _, err := svc.CancelTask(ctx, admin, repo.ID, taskID); err == nil {
		t.Fatal("cancel finished task succeeded")
	} else if !strings.Contains(err.Error(), "already finished") {
		t.Fatalf("cancel finished error = %v, want already finished", err)
	}
	parent, err := dao.NewTaskRepository().GetByID(ctx, taskID)
	if err != nil {
		t.Fatalf("load parent: %v", err)
	}
	if parent.Status != model.TaskStatusSuccess {
		t.Fatalf("parent status after rejected cancel = %q, want success", parent.Status)
	}
}
