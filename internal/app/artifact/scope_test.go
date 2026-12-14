// scope_test.go issue #75/#79：物料列表与单读的项目数据范围 + 上传写权限——
// 跨部门隔离、越权读 404（不泄露存在性）、超管全量、未指定项目行仅创建者
// 可见、上传必须有写权限（项目管理员/超管；全局库仅超管）。
package artifact

import (
	"context"
	"errors"
	"strings"
	"testing"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// assertCode 断言错误是指定业务码的 BizError。
func assertCode(t *testing.T, err error, code int) {
	t.Helper()
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("error = %v, want BizError %d", err, code)
	}
	if biz.BizCode != code {
		t.Fatalf("biz code = %d, want %d (message %q)", biz.BizCode, code, biz.Message)
	}
}

// listIDs 把列表结果压成 ID 集合断言用。
func listIDs(rows []*model.Artifact) map[uint64]bool {
	ids := map[uint64]bool{}
	for _, r := range rows {
		ids[r.ID] = true
	}
	return ids
}

// TestListAndReadProjectScoping 部门视角的列表/单读范围（issue #75 判据 +
// issue #79 越权读 404）：
//   - 项目 A 的物料不得出现在项目 B 的列表里；
//   - 非成员按 project_id 读列表 = 403 no permission for project；
//   - 跨项目直连读取（详情/下载共用 GetFor）= 404（id 可遍历，不泄露存在性）；
//   - 超管全量；未指定项目（project_id=0）行仅创建者（超管）可见。
func TestListAndReadProjectScoping(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()

	prepo := dao.NewProjectRepository()
	deptA := &model.Project{Name: "dept-a", OwnerID: 1}
	deptB := &model.Project{Name: "dept-b", OwnerID: 1}
	if err := prepo.Create(ctx, deptA); err != nil {
		t.Fatalf("create dept-a: %v", err)
	}
	if err := prepo.Create(ctx, deptB); err != nil {
		t.Fatalf("create dept-b: %v", err)
	}

	alice := &model.User{ID: 11, Username: "alice"} // 部门 A 项目管理员（可上传）
	bob := &model.User{ID: 12, Username: "bob"}     // 部门 B 项目管理员（可上传）
	carol := &model.User{ID: 13, Username: "carol"} // 部门 A 只读成员（不可上传）
	admin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}
	members := []struct {
		user      *model.User
		projectID uint64
		role      string
	}{
		{alice, deptA.ID, model.ProjectRoleAdmin},
		{bob, deptB.ID, model.ProjectRoleAdmin},
		{carol, deptA.ID, model.ProjectRoleMember},
	}
	for _, m := range members {
		if err := prepo.AddMember(ctx, &model.ProjectMember{
			ProjectID: m.projectID, UserID: m.user.ID, Role: m.role,
		}); err != nil {
			t.Fatalf("add member %s: %v", m.user.Username, err)
		}
	}

	save := func(operator *model.User, projectID uint64, name, payload string) *model.Artifact {
		t.Helper()
		art, err := svc.Save(ctx, operator, projectID, name, name+".bin",
			"application/octet-stream", strings.NewReader(payload), int64(len(payload)))
		if err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
		return art
	}
	artA := save(alice, deptA.ID, "pkg-a", "bytes-a")
	artB := save(bob, deptB.ID, "pkg-b", "bytes-b")
	artG := save(admin, 0, "pkg-g", "bytes-g") // 超管建的未指定项目行

	// bob（部门 B）不传 project_id：只见本部门——部门 A 与全局行都不得出现。
	rows, total, _, _, err := svc.List(ctx, bob, 0, 1, 50, "")
	if err != nil {
		t.Fatalf("bob list: %v", err)
	}
	ids := listIDs(rows)
	if total != 1 || !ids[artB.ID] || ids[artA.ID] || ids[artG.ID] {
		t.Fatalf("bob list leak/miss: total=%d ids=%v want only %d", total, ids, artB.ID)
	}

	// bob 显式读部门 A：非成员 403 no permission for project（与项目级接口同口径）。
	_, _, _, _, err = svc.List(ctx, bob, deptA.ID, 1, 50, "")
	assertCode(t, err, apperrors.CodeForbidden)

	// alice 不传 project_id：只有本部门行（全局行非她创建，不再出现）。
	rows, total, _, _, err = svc.List(ctx, alice, 0, 1, 50, "")
	if err != nil {
		t.Fatalf("alice list: %v", err)
	}
	ids = listIDs(rows)
	if total != 1 || !ids[artA.ID] || ids[artB.ID] || ids[artG.ID] {
		t.Fatalf("alice list wrong scope: total=%d ids=%v", total, ids)
	}

	// alice 显式读部门 A：只有本部门行。
	rows, total, _, _, err = svc.List(ctx, alice, deptA.ID, 1, 50, "")
	if err != nil {
		t.Fatalf("alice list project filter: %v", err)
	}
	ids = listIDs(rows)
	if total != 1 || !ids[artA.ID] {
		t.Fatalf("alice project list wrong: total=%d ids=%v", total, ids)
	}

	// 超管全量。
	rows, total, _, _, err = svc.List(ctx, admin, 0, 1, 50, "")
	if err != nil {
		t.Fatalf("admin list: %v", err)
	}
	if total != 3 || len(listIDs(rows)) != 3 {
		t.Fatalf("admin list = %d rows, want 3", total)
	}

	// 跨项目直连读取（详情 / 下载共用 GetFor）：404 不泄露存在性（issue #79）。
	if _, err := svc.GetFor(ctx, bob, artA.ID); err == nil {
		t.Fatal("bob must not read dept-a artifact")
	} else {
		assertCode(t, err, apperrors.CodeNotFound)
	}
	// 全局行（创建者=超管）对普通用户同样 404。
	if _, err := svc.GetFor(ctx, alice, artG.ID); err == nil {
		t.Fatal("alice must not read superadmin's unassigned artifact")
	} else {
		assertCode(t, err, apperrors.CodeNotFound)
	}
	// 项目成员读本部门行：放行。
	if _, err := svc.GetFor(ctx, alice, artA.ID); err != nil {
		t.Fatalf("member read own dept artifact: %v", err)
	}
	// 超管放行。
	if _, err := svc.GetFor(ctx, admin, artA.ID); err != nil {
		t.Fatalf("admin read: %v", err)
	}
	// 不存在的物料：404 同形（不区分「不存在」与「越权」）。
	if _, err := svc.GetFor(ctx, admin, 424242); err == nil {
		t.Fatal("missing artifact must 404")
	} else {
		assertCode(t, err, apperrors.CodeNotFound)
	}

	// 上传写权限（issue #79）：
	// 非成员写他人项目 → 403。
	if _, err := svc.Save(ctx, bob, deptA.ID, "pkg-intrude", "x.bin",
		"application/octet-stream", strings.NewReader("intrude"), 7); err == nil {
		t.Fatal("bob must not upload into dept-a")
	} else {
		assertCode(t, err, apperrors.CodeForbidden)
	}
	// 只读成员写本项目 → 403（member 只读，写入面要项目管理员）。
	if _, err := svc.Save(ctx, carol, deptA.ID, "pkg-readonly", "x.bin",
		"application/octet-stream", strings.NewReader("ro"), 2); err == nil {
		t.Fatal("read-only member must not upload into own project")
	} else {
		assertCode(t, err, apperrors.CodeForbidden)
	}
	// 普通用户写全局库（无 project_id）→ 403（issue #79 复现第 1 步）。
	if _, err := svc.Save(ctx, alice, 0, "pkg-global", "x.bin",
		"application/octet-stream", strings.NewReader("glob"), 4); err == nil {
		t.Fatal("non-super-admin must not upload without project_id")
	} else {
		assertCode(t, err, apperrors.CodeForbidden)
	}
}
