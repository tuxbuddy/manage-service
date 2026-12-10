package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	repositorysvc "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 仓库节点页展开一个节点时要看的三张表：仓库分发 / 空间检查 / 最近任务。
// 原版 nodes.vue 有，新版此前没有；这里验证按节点聚合的口径与项目隔离。
func TestStorageNodeOverview(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repositorysvc.NewService()

	root := filepath.Join(t.TempDir(), "repo-root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	node, err := svc.CreateStorageNode(ctx, e.admin, e.project.ID, repositorysvc.StorageNodeInput{
		Name: "node-a", Kind: "local", RootPath: root,
	})
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repositorysvc.CreateInput{
		Name: "el9", PackageFormat: model.PackageFormatRPM, Arch: "x86_64", MirrorPath: "/repo/el9",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}

	if err := dao.NewStorageDistributionRepository().Upsert(ctx, &model.RepositoryStorageDistribution{
		RepositoryID: repo.ID, NodeID: node.ID, RevisionID: 7, Status: "applied",
	}); err != nil {
		t.Fatalf("upsert distribution: %v", err)
	}
	if _, err := svc.Preflight(ctx, e.admin, repo.ID, node.ID); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if err := dao.NewNodeTaskRepository().Create(ctx, &model.RepositoryNodeTask{
		NodeID: node.ID, RepositoryID: repo.ID, TaskID: 1, Type: "repository_publish",
		Status: "done", Progress: 100, Message: "ok",
	}); err != nil {
		t.Fatalf("create node task: %v", err)
	}

	overview, err := svc.NodeOverview(ctx, e.admin, e.project.ID, node.ID)
	if err != nil {
		t.Fatalf("node overview: %v", err)
	}
	if len(overview.Repositories) != 1 || overview.Repositories[0].Name != "el9" ||
		overview.Repositories[0].RevisionID != 7 || overview.Repositories[0].Status != "applied" {
		t.Fatalf("repositories = %+v", overview.Repositories)
	}
	if len(overview.Preflights) != 1 || overview.Preflights[0].RepositoryName != "el9" ||
		overview.Preflights[0].Status != "success" {
		t.Fatalf("preflights = %+v", overview.Preflights)
	}
	if len(overview.Tasks) != 1 || overview.Tasks[0].Type != "repository_publish" ||
		overview.Tasks[0].Status != "done" {
		t.Fatalf("tasks = %+v", overview.Tasks)
	}

	// 别的项目的节点不能被跨项目读到（节点归属校验）。
	other, err := svc.CreateStorageNode(ctx, e.admin, e.project.ID, repositorysvc.StorageNodeInput{
		Name: "node-b", Kind: "local", RootPath: root,
	})
	if err != nil {
		t.Fatalf("create other node: %v", err)
	}
	overview, err = svc.NodeOverview(ctx, e.admin, e.project.ID, other.ID)
	if err != nil {
		t.Fatalf("overview other node: %v", err)
	}
	if len(overview.Repositories) != 0 || len(overview.Preflights) != 0 || len(overview.Tasks) != 0 {
		t.Fatalf("other node should be empty: %+v", overview)
	}
}
