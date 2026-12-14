package instance

import (
	"context"
	"testing"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newClusterTestEnv 准备内存库 + 超管 + 一个项目。
func newClusterTestEnv(t *testing.T) (*Service, *model.User, uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret:            "unit-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	authService := authsvc.NewService()
	if _, err := authService.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	project, err := projectsvc.NewService().Create(ctx, admin, "集群测试", "cluster-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return NewService(), admin, project.ID
}

// 集群名在项目内唯一：重名必须报冲突，而不是撞唯一索引变成 500 数据库错误。
func TestCreateClusterRejectsDuplicateName(t *testing.T) {
	svc, admin, projectID := newClusterTestEnv(t)
	ctx := context.Background()

	if _, err := svc.CreateCluster(ctx, admin, projectID, "k8s", ""); err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	_, err := svc.CreateCluster(ctx, admin, projectID, "k8s", "")
	if err == nil {
		t.Fatal("duplicate cluster name accepted")
	}
	if code := apperrors.GetErrorCode(err); code != apperrors.CodeConflict {
		t.Fatalf("duplicate cluster name code = %d, want %d (%v)", code, apperrors.CodeConflict, err)
	}
	// issue #65：冲突提示必须是中文（前端直接展示 message）。
	if msg := apperrors.MessageOf(err); msg != "环境名称已存在" {
		t.Fatalf("duplicate cluster message = %q, want 环境名称已存在", msg)
	}

	// 不同项目可以同名。
	other, err := projectsvc.NewService().Create(ctx, admin, "另一个项目", "other-project", "")
	if err != nil {
		t.Fatalf("create other project: %v", err)
	}
	if _, err := svc.CreateCluster(ctx, admin, other.ID, "k8s", ""); err != nil {
		t.Fatalf("same name in another project should be allowed: %v", err)
	}
}

// 改名撞上同项目已有集群名同样要报冲突；改成自己原来的名字不算冲突。
func TestUpdateClusterRejectsDuplicateName(t *testing.T) {
	svc, admin, projectID := newClusterTestEnv(t)
	ctx := context.Background()

	first, err := svc.CreateCluster(ctx, admin, projectID, "k8s-a", "")
	if err != nil {
		t.Fatalf("create cluster a: %v", err)
	}
	second, err := svc.CreateCluster(ctx, admin, projectID, "k8s-b", "")
	if err != nil {
		t.Fatalf("create cluster b: %v", err)
	}

	if _, err := svc.UpdateCluster(ctx, admin, second.ID, strPtr("k8s-a"), nil); err == nil {
		t.Fatal("duplicate rename accepted")
	} else if code := apperrors.GetErrorCode(err); code != apperrors.CodeConflict {
		t.Fatalf("duplicate rename code = %d, want %d (%v)", code, apperrors.CodeConflict, err)
	} else if msg := apperrors.MessageOf(err); msg != "环境名称已存在" {
		// issue #65：改名冲突同样是中文提示。
		t.Fatalf("duplicate rename message = %q, want 环境名称已存在", msg)
	}

	// 保持原名不算重名。
	if _, err := svc.UpdateCluster(ctx, admin, second.ID, strPtr("k8s-b"), strPtr("desc")); err != nil {
		t.Fatalf("rename to same name should be allowed: %v", err)
	}
	// 改成别的名字允许。
	if _, err := svc.UpdateCluster(ctx, admin, second.ID, strPtr("k8s-c"), nil); err != nil {
		t.Fatalf("rename to new name should be allowed: %v", err)
	}
	_ = first
}

func strPtr(s string) *string { return &s }
