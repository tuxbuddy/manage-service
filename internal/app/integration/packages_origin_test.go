package integration

import (
	"context"
	"testing"

	repositorysvc "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 原版仓库详情有「来源」列（sync / upload）。字段一直在 RepositoryPackage 上，
// 但 PackageView 和 PB 都没带出来，前端永远看不到——这里钉住透出行为。
func TestListPackagesExposesOrigin(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repositorysvc.NewService()

	repo, err := svc.Create(ctx, e.admin, e.project.ID, repositorysvc.CreateInput{
		Name: "el9", PackageFormat: model.PackageFormatRPM, Arch: "x86_64", MirrorPath: "/repo/el9",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	packages := dao.NewPackageRepository()
	for _, pkg := range []*model.RepositoryPackage{
		{RepositoryID: repo.ID, Name: "bash", Version: "5.1.8", Release: "6", Arch: "x86_64", Origin: "sync", Size: 100},
		{RepositoryID: repo.ID, Name: "vim", Version: "9.0", Release: "1", Arch: "x86_64", Origin: "upload", Size: 200},
	} {
		if err := packages.Create(ctx, pkg); err != nil {
			t.Fatalf("create package: %v", err)
		}
	}

	views, total, _, _, err := svc.ListPackages(ctx, e.admin, repo.ID, 0, 0, "")
	if err != nil {
		t.Fatalf("list packages: %v", err)
	}
	if total != 2 || len(views) != 2 {
		t.Fatalf("packages = %d total %d", len(views), total)
	}
	origins := map[string]string{}
	for _, view := range views {
		origins[view.Name] = view.Origin
		// 入库时间由 dao 在 Create/Replace 时统一补写，读回必须非零。
		if view.CreatedAt.IsZero() {
			t.Fatalf("%s created_at not stamped", view.Name)
		}
	}
	if origins["bash"] != "sync" || origins["vim"] != "upload" {
		t.Fatalf("origins = %v, want bash=sync vim=upload", origins)
	}

	// 单查与列表必须同一口径：详情页概览的「软件包 / 内容大小」来自 Get，
	// 曾经 Get 不填统计，导致详情显示 0 而列表显示 2。
	single, err := svc.Get(ctx, e.admin, repo.ID)
	if err != nil {
		t.Fatalf("get repository: %v", err)
	}
	if single.PackageCount != 2 {
		t.Fatalf("single package_count = %d, want 2", single.PackageCount)
	}
	if single.ContentBytes != 300 {
		t.Fatalf("single content_bytes = %d, want 300", single.ContentBytes)
	}
	listed, _, _, _, err := svc.List(ctx, e.admin, e.project.ID, 1, 20, "", "")
	if err != nil || len(listed) != 1 {
		t.Fatalf("list = %d err %v", len(listed), err)
	}
	if listed[0].PackageCount != single.PackageCount || listed[0].ContentBytes != single.ContentBytes {
		t.Fatalf("list(%d/%d) != get(%d/%d)", listed[0].PackageCount, listed[0].ContentBytes,
			single.PackageCount, single.ContentBytes)
	}
}
