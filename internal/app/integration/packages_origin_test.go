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
		{RepositoryID: repo.ID, Name: "bash", Version: "5.1.8", Release: "6", Arch: "x86_64", Origin: "sync"},
		{RepositoryID: repo.ID, Name: "vim", Version: "9.0", Release: "1", Arch: "x86_64", Origin: "upload"},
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
}
