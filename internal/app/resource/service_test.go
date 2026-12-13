package resource

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func setup(t *testing.T) (*Service, *model.User, *model.Project, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-res-1", ProjectID: project.ID,
		Hostname: "node-1", IP: "10.0.0.1", Arch: "arm64",
		OSFamily: "anolis", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return NewService(), admin, project, agent
}

func TestResolveByStableUUID(t *testing.T) {
	svc, admin, project, agent := setup(t)
	res, err := svc.Resolve(context.Background(), admin, "uuid-res-1")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Kind != KindLinuxHost || res.ID != "uuid-res-1" {
		t.Fatalf("resource = %+v", res)
	}
	if res.ProjectID != project.ID || res.AgentID != agent.ID || res.Hostname != "node-1" {
		t.Fatalf("resource = %+v", res)
	}
	// IP 是属性：labels 携带资产元信息。
	if res.Labels["arch"] != "arm64" || res.Labels["os.family"] != "anolis" {
		t.Fatalf("labels = %+v", res.Labels)
	}
	// AgentRef 与 Resolve 一致。
	if ref := AgentRef(agent); ref.Kind != KindLinuxHost || ref.ID != "uuid-res-1" {
		t.Fatalf("ref = %+v", ref)
	}
}

func TestResolveBridgesNumericID(t *testing.T) {
	svc, admin, _, agent := setup(t)
	ctx := context.Background()
	// 两种桥接形态：裸数字与 agent-<id> 前缀。
	for _, form := range []string{"", "agent-"} {
		want := fmt.Sprintf("%s%d", form, agent.ID)
		res, err := svc.Resolve(ctx, admin, want)
		if err != nil || res.ID != "uuid-res-1" {
			t.Fatalf("bridge %q: res=%+v err %v", want, res, err)
		}
	}
}

func TestResolveVisibilityScoped(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	// 非成员用户：项目内资源按不存在处理（存在性不泄露）。
	outsider := &model.User{Username: "outsider", PasswordHash: "x",
		Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, outsider); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Resolve(ctx, outsider, agent.AgentUUID); err == nil {
		t.Fatal("outsider resolved resource")
	}
	// 成员（非超管）只能解析自己项目内的资源。
	member := &model.User{Username: "member", PasswordHash: "x",
		Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, member); err != nil {
		t.Fatal(err)
	}
	if err := dao.NewProjectRepository().AddMember(ctx, &model.ProjectMember{
		ProjectID: project.ID, UserID: member.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Resolve(ctx, member, agent.AgentUUID); err != nil {
		t.Fatalf("member resolve own project: %v", err)
	}
	other := &model.Project{Name: "other", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, other,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	otherAgent := &model.Agent{AgentUUID: "uuid-other", ProjectID: other.ID,
		Hostname: "other", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC()}
	if err := dao.NewAgentRepository().Create(ctx, otherAgent); err != nil {
		t.Fatal(err)
	}
	// 成员跨项目解析：拒绝（存在性不泄露）。
	if _, err := svc.Resolve(ctx, member, otherAgent.AgentUUID); err == nil {
		t.Fatal("cross-project resource resolved")
	}
	// 超管不受限。
	if _, err := svc.Resolve(ctx, admin, otherAgent.AgentUUID); err != nil {
		t.Fatalf("super admin resolve: %v", err)
	}
}

func TestResolveUnknownAndEmpty(t *testing.T) {
	svc, admin, _, _ := setup(t)
	if _, err := svc.Resolve(context.Background(), admin, "uuid-missing"); err == nil {
		t.Fatal("unknown resource resolved")
	}
	if _, err := svc.Resolve(context.Background(), admin, "  "); err == nil {
		t.Fatal("empty resource_id accepted")
	}
	// uuid 缺失的脏数据：AgentRef 降级为数字桥接形态。
	broken := &model.Agent{ID: 42, AgentUUID: "", Hostname: "broken"}
	if ref := AgentRef(broken); ref.ID != "agent-42" {
		t.Fatalf("legacy ref = %+v", ref)
	}
}
