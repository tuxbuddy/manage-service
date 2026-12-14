package project

import (
	"context"
	"errors"
	"testing"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// testEnv 提供认证 + 项目两个服务与三个预置用户（admin 超管、alice、bob、carol）。
type testEnv struct {
	auth  *authsvc.Service
	proj  *Service
	admin *model.User
	alice *model.User
	bob   *model.User
	carol *model.User
	users *dao.UserRepository
	ctx   context.Context
}

func newTestEnv(t *testing.T) *testEnv {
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
	users := dao.NewUserRepository()
	admin, err := users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	makeUser := func(username string) *model.User {
		if _, err := authService.CreateUser(ctx, admin, authsvc.CreateUserInput{
			Username: username, Password: username + "-pass", DisplayName: username,
		}); err != nil {
			t.Fatalf("create %s: %v", username, err)
		}
		user, err := users.GetByUsername(ctx, username)
		if err != nil {
			t.Fatalf("load %s: %v", username, err)
		}
		return user
	}
	return &testEnv{
		auth:  authService,
		proj:  NewService(),
		admin: admin,
		alice: makeUser("alice"),
		bob:   makeUser("bob"),
		carol: makeUser("carol"),
		users: users,
		ctx:   ctx,
	}
}

func assertBizCode(t *testing.T, err error, code int) {
	t.Helper()
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("error = %v, want BizError %d", err, code)
	}
	if biz.BizCode != code {
		t.Fatalf("biz code = %d, want %d (%s)", biz.BizCode, code, biz.Message)
	}
}

func TestProjectLifecycleAndMembers(t *testing.T) {
	env := newTestEnv(t)

	// alice 创建项目，自动成为管理员
	created, err := env.proj.Create(env.ctx, env.alice, "Alpha 项目", "alpha", "第一个项目")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if created.MyRole != model.ProjectRoleAdmin || created.MemberCount != 1 || created.OwnerID != env.alice.ID {
		t.Fatalf("unexpected project view: %+v", created)
	}

	// alice 可见，bob 不可见
	views, total, _, _, err := env.proj.List(env.ctx, env.alice, 0, 0, "")
	if err != nil || total != 1 || len(views) != 1 || views[0].MyRole != model.ProjectRoleAdmin {
		t.Fatalf("alice list = %+v total %d err %v", views, total, err)
	}
	views, total, _, _, err = env.proj.List(env.ctx, env.bob, 0, 0, "")
	if err != nil || total != 0 || len(views) != 0 {
		t.Fatalf("bob list before join = %+v total %d err %v", views, total, err)
	}
	_, err = env.proj.Get(env.ctx, env.carol, created.ID)
	assertBizCode(t, err, apperrors.CodeForbidden)

	// alice 把 bob 加为 member
	member, err := env.proj.AddMember(env.ctx, env.alice, created.ID, env.bob.ID, model.ProjectRoleMember)
	if err != nil {
		t.Fatalf("add bob: %v", err)
	}
	if member.UserID != env.bob.ID || member.Username != "bob" || member.Role != model.ProjectRoleMember {
		t.Fatalf("unexpected member view: %+v", member)
	}

	// bob 可见但只能读
	views, total, _, _, err = env.proj.List(env.ctx, env.bob, 0, 0, "")
	if err != nil || total != 1 || views[0].MyRole != model.ProjectRoleMember {
		t.Fatalf("bob list after join = %+v total %d err %v", views, total, err)
	}
	got, err := env.proj.Get(env.ctx, env.bob, created.ID)
	if err != nil || got.Name != "Alpha 项目" {
		t.Fatalf("bob get = %+v err %v", got, err)
	}
	_, err = env.proj.Update(env.ctx, env.bob, created.ID, "hacked", "")
	assertBizCode(t, err, apperrors.CodeForbidden)
	_, err = env.proj.AddMember(env.ctx, env.bob, created.ID, env.carol.ID, model.ProjectRoleMember)
	assertBizCode(t, err, apperrors.CodeForbidden)

	// 成员列表：alice 与 bob
	members, err := env.proj.ListMembers(env.ctx, env.bob, created.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("members = %+v err %v", members, err)
	}

	// alice 改名与描述
	updated, err := env.proj.Update(env.ctx, env.alice, created.ID, "Alpha 2", "更新描述")
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if updated.Name != "Alpha 2" || updated.Description != "更新描述" {
		t.Fatalf("unexpected updated project: %+v", updated)
	}

	// 升级 bob 为项目管理员后可以改名
	if _, err := env.proj.AddMember(env.ctx, env.alice, created.ID, env.bob.ID, model.ProjectRoleAdmin); err != nil {
		t.Fatalf("promote bob: %v", err)
	}
	if _, err := env.proj.Update(env.ctx, env.bob, created.ID, "Alpha 3", ""); err != nil {
		t.Fatalf("bob update after promote: %v", err)
	}

	// 超级管理员：可见全部、角色为 global
	views, total, _, _, err = env.proj.List(env.ctx, env.admin, 0, 0, "")
	if err != nil || total != 1 || views[0].MyRole != GlobalRole {
		t.Fatalf("admin list = %+v total %d err %v", views, total, err)
	}
}

func TestProjectValidation(t *testing.T) {
	env := newTestEnv(t)

	_, err := env.proj.Create(env.ctx, env.alice, "  ", "", "")
	assertBizCode(t, err, apperrors.CodeBadRequest)

	project, err := env.proj.Create(env.ctx, env.alice, "P1", "", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err = env.proj.AddMember(env.ctx, env.alice, project.ID, env.bob.ID, "owner")
	assertBizCode(t, err, apperrors.CodeBadRequest)
	_, err = env.proj.AddMember(env.ctx, env.alice, project.ID, 99999, model.ProjectRoleMember)
	assertBizCode(t, err, apperrors.CodeNotFound)
	_, err = env.proj.Get(env.ctx, env.alice, 99999)
	assertBizCode(t, err, apperrors.CodeNotFound)
	_, err = env.proj.Update(env.ctx, env.alice, project.ID, "", "")
	if err != nil {
		t.Fatalf("update with empty name should keep name: %v", err)
	}
	_, err = ParseID("abc")
	assertBizCode(t, err, apperrors.CodeBadRequest)
	if id, err := ParseID(" 42 "); err != nil || id != 42 {
		t.Fatalf("ParseID(42) = %d, %v", id, err)
	}
}

func TestListKeywordAndPaging(t *testing.T) {
	env := newTestEnv(t)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		if _, err := env.proj.Create(env.ctx, env.admin, name, name, ""); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	views, total, page, pageSize, err := env.proj.List(env.ctx, env.admin, 1, 2, "")
	if err != nil || total != 3 || len(views) != 2 || page != 1 || pageSize != 2 {
		t.Fatalf("paging = %d views total %d page %d size %d err %v", len(views), total, page, pageSize, err)
	}
	views, total, _, _, err = env.proj.List(env.ctx, env.admin, 1, 20, "et")
	if err != nil || total != 1 || views[0].Name != "beta" {
		t.Fatalf("keyword = %+v total %d err %v", views, total, err)
	}
	_, _, _, pageSize, err = env.proj.List(env.ctx, env.admin, 1, 1000, "")
	if err != nil || pageSize != maxPageSize {
		t.Fatalf("pageSize cap = %d err %v", pageSize, err)
	}
}

// TestUpdateProfileIsPartialPatch 回归「只改一个字段却把另一个清空」。
//
// 修复前 UpdateProfile 用值语义接收 en_name / organization：请求里没带的字段
// 会被写成空串，于是「只改所属组织」会把英文简称抹掉，「只改英文简称」会把
// 组织抹掉。43 环境上真实发生过一次（往 /profile 发描述，en_name 被清空）。
// 现在 nil = 本次不改，空串 = 明确清空。
func TestUpdateProfileIsPartialPatch(t *testing.T) {
	env := newTestEnv(t)
	ctx := env.ctx
	created, err := env.proj.Create(ctx, env.admin, "43集群", "k3s43", "初始描述")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	strPtr := func(s string) *string { return &s }

	// 只改 organization：en_name 必须原样保留。
	if _, err := env.proj.UpdateProfile(ctx, env.admin, created.ID, nil, strPtr("研发部")); err != nil {
		t.Fatalf("update organization only: %v", err)
	}
	view, err := env.proj.Get(ctx, env.admin, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.EnName != "k3s43" || view.Organization != "研发部" {
		t.Fatalf("after organization-only patch: en_name=%q organization=%q", view.EnName, view.Organization)
	}

	// 只改 en_name：organization 必须原样保留。
	if _, err := env.proj.UpdateProfile(ctx, env.admin, created.ID, strPtr("k3s43-lab"), nil); err != nil {
		t.Fatalf("update en_name only: %v", err)
	}
	view, _ = env.proj.Get(ctx, env.admin, created.ID)
	if view.EnName != "k3s43-lab" || view.Organization != "研发部" {
		t.Fatalf("after en_name-only patch: en_name=%q organization=%q", view.EnName, view.Organization)
	}

	// 空 PATCH：两个字段都不动。
	if _, err := env.proj.UpdateProfile(ctx, env.admin, created.ID, nil, nil); err != nil {
		t.Fatalf("empty patch: %v", err)
	}
	view, _ = env.proj.Get(ctx, env.admin, created.ID)
	if view.EnName != "k3s43-lab" || view.Organization != "研发部" {
		t.Fatalf("empty patch changed fields: en_name=%q organization=%q", view.EnName, view.Organization)
	}

	// 显式空串：这才是「清空」。
	if _, err := env.proj.UpdateProfile(ctx, env.admin, created.ID, nil, strPtr("")); err != nil {
		t.Fatalf("clear organization: %v", err)
	}
	view, _ = env.proj.Get(ctx, env.admin, created.ID)
	if view.Organization != "" || view.EnName != "k3s43-lab" {
		t.Fatalf("clear organization: organization=%q en_name=%q", view.Organization, view.EnName)
	}
}

// TestProjectDuplicateConflictsAreChinese issue #65：部门（项目）名称 / 标识
// 唯一性冲突必须返回中文提示，与用户、环境冲突统一（前端直接展示 message）。
func TestProjectDuplicateConflictsAreChinese(t *testing.T) {
	env := newTestEnv(t)
	if _, err := env.proj.Create(env.ctx, env.alice, "研发部", "rd", ""); err != nil {
		t.Fatalf("create dept: %v", err)
	}
	_, err := env.proj.Create(env.ctx, env.alice, "研发部", "rd-2", "")
	assertBizCode(t, err, apperrors.CodeConflict)
	if msg := apperrors.MessageOf(err); msg != "部门名称已存在" {
		t.Fatalf("duplicate name message = %q, want 部门名称已存在", msg)
	}
	_, err = env.proj.Create(env.ctx, env.alice, "市场部", "rd", "")
	assertBizCode(t, err, apperrors.CodeConflict)
	if msg := apperrors.MessageOf(err); msg != "部门标识已存在" {
		t.Fatalf("duplicate en_name message = %q, want 部门标识已存在", msg)
	}
}
