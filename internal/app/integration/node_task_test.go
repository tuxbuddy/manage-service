package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRemoteNodeTaskQueue(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	view, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "remote-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/remote",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSource(ctx, e.admin, view.ID, "upstream", "https://example.com/repo"); err != nil {
		t.Fatal(err)
	}
	node, err := svc.CreateStorageNode(ctx, e.admin, e.project.ID, repoapp.StorageNodeInput{
		Name: "node-a", Kind: "remote", BaseURL: "http://127.0.0.1:19090",
	})
	if err != nil {
		t.Fatal(err)
	}

	task, err := svc.SyncRemote(ctx, e.admin, view.ID, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != model.TaskStatusPending {
		t.Fatalf("queued task = %+v", task)
	}
	claimed, err := svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed = %+v err=%v", claimed, err)
	}
	result, _ := json.Marshal(repoapp.NodeTaskResult{Packages: []*model.RepositoryPackage{
		{Name: "demo", Version: "1.0", Release: "1", Arch: "x86_64", Location: "demo.rpm",
			ChecksumType: "sha256", Checksum: "abc", MetadataPath: "meta/demo",
			UpstreamURL: "https://example.com/demo.rpm"},
	}, Count: 1})
	committed, err := svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "success", "ok", string(result))
	if err != nil || committed.Status != model.TaskStatusSuccess {
		t.Fatalf("commit sync = %+v err=%v", committed, err)
	}
	pkgs, err := dao.NewPackageRepository().ListAll(ctx, view.ID)
	if err != nil || len(pkgs) != 1 || pkgs[0].Origin != "sync" {
		t.Fatalf("packages = %+v err=%v", pkgs, err)
	}

	publishTask, err := svc.PublishRemote(ctx, e.admin, view.ID, node.ID)
	if err != nil || publishTask.Status != model.TaskStatusPending {
		t.Fatalf("publish task = %+v err=%v", publishTask, err)
	}
	claimed, err = svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed publish = %+v err=%v", claimed, err)
	}
	publishResult, _ := json.Marshal(repoapp.NodeTaskResult{
		Revision: "rev-1", PackageCount: 1, Signed: true, SigningKeyID: "key-1", SigningKeyName: "node",
	})
	committed, err = svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "success", "ok", string(publishResult))
	if err != nil || committed.Status != model.TaskStatusSuccess {
		t.Fatalf("commit publish = %+v err=%v", committed, err)
	}
	if _, err := dao.NewRevisionRepository().GetByKey(ctx, view.ID, "rev-1"); err != nil {
		t.Fatalf("revision not recorded: %v", err)
	}

	distribution, err := svc.DistributeToNode(ctx, e.admin, view.ID, node.ID, "rev-1")
	if err != nil || distribution.Status != model.DistributionPending {
		t.Fatalf("distribution = %+v err=%v", distribution, err)
	}
	claimed, err = svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed distribute = %+v err=%v", claimed, err)
	}
	committed, err = svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "success", "ok", `{"ok":true}`)
	if err != nil || committed.Status != model.TaskStatusSuccess {
		t.Fatalf("commit distribute = %+v err=%v", committed, err)
	}
	distributions, err := dao.NewStorageDistributionRepository().List(ctx, view.ID)
	if err != nil || len(distributions) != 1 || distributions[0].Status != model.DistributionApplied {
		t.Fatalf("distributions = %+v err=%v", distributions, err)
	}

	// 取消 queued 任务后不应再被 worker 领取。
	if _, err := svc.SyncRemote(ctx, e.admin, view.ID, node.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err = svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed for cancel = %+v err=%v", claimed, err)
	}
	if _, err := svc.CancelTask(ctx, e.admin, view.ID, claimed[0].TaskID); err != nil {
		t.Fatal(err)
	}
	claimed, err = svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("canceled task claimed = %+v err=%v", claimed, err)
	}

	// 失败任务可以重新入队。
	if _, err := svc.SyncRemote(ctx, e.admin, view.ID, node.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err = svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed for retry = %+v err=%v", claimed, err)
	}
	if _, err := svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "failed", "boom", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RetryTask(ctx, e.admin, view.ID, claimed[0].TaskID); err != nil {
		t.Fatal(err)
	}
	claimed, err = svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("requeued task = %+v err=%v", claimed, err)
	}

	// migrate 任务按文件清单由节点拉取。
	repoRoot := filepath.Join(conf.GlobalConfig.Repository.PublishRoot, "repos", fmt.Sprint(view.ID))
	if err := os.MkdirAll(filepath.Join(repoRoot, "meta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "meta", "hello.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	migrateTask, err := svc.MigrateRepository(ctx, e.admin, view.ID, node.ID)
	if err != nil || migrateTask.Status != model.TaskStatusPending {
		t.Fatalf("migrate task = %+v err=%v", migrateTask, err)
	}
	claimed, err = svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("migrate claim = %+v err=%v", claimed, err)
	}
	var migratePayload repoapp.NodeTaskPayload
	if err := json.Unmarshal(claimed[0].Payload, &migratePayload); err != nil {
		t.Fatal(err)
	}
	if len(migratePayload.Files) != 1 || migratePayload.Files[0].Path != "meta/hello.txt" {
		t.Fatalf("migrate payload = %+v", migratePayload)
	}
	if _, err := svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "success", "migrated",
		`{"count":1}`); err != nil {
		t.Fatal(err)
	}
	path, err := svc.RepositoryFilePathForNode(ctx, node.ID, view.ID, "meta/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "hello" {
		t.Fatalf("file path = %s data=%q err=%v", path, data, err)
	}

	// enrollment token 只能兑换一次。
	enrollToken, _, err := svc.CreateEnrollment(ctx, e.admin, view.ID, node.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := svc.ExchangeEnrollment(ctx, enrollToken, "1.0.0")
	if err != nil || enrolled.NodeID != node.ID || enrolled.NodeToken == "" {
		t.Fatalf("enroll = %+v err=%v", enrolled, err)
	}
	if _, err := svc.ExchangeEnrollment(ctx, enrollToken, "1.0.0"); err == nil {
		t.Fatal("enrollment token reused")
	}
}
