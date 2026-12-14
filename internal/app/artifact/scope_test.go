// scope_test.go issue #75：物料列表与单读的项目数据范围——跨部门隔离 +
// 超管全量 + 未指定项目行仅创建者可见。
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

// TestListAndReadProjectScoping 三个部门视角的列表/单读范围（issue #75 判据）：
//   - 项目 A 的物料不得出现在项目 B 的列表里；
//   - 非成员按 project_id 读列表 = 403 no permission for project；
//   - 跨项目直连读取（详情/下载共用 GetFor）= 403；
//   - 超管全量；未指定项目（project_id=0）行仅创建者可见。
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

	alice := &model.User{ID: 11, Username: "alice"} // 部门 A 成员
	bob := &model.User{ID: 12, Username: "bob"}     // 部门 B 成员
	admin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}
	if err := prepo.AddMember(ctx, &model.ProjectMember{
		ProjectID: deptA.ID, UserID: alice.ID, Role: model.ProjectRoleMember,
	}); err != nil {
		t.Fatalf("add alice: %v", err)
	}
	if err := prepo.AddMember(ctx, &model.ProjectMember{
		ProjectID: deptB.ID, UserID: bob.ID, Role: model.ProjectRoleMember,
	}); err != nil {
		t.Fatalf("add bob: %v", err)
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
	artG := save(alice, 0, "pkg-g", "bytes-g") // 未指定项目

	// bob（部门 B）不传 project_id：只见本部门 + 自己的未指定项目行——
	// 部门 A 的物料与 alice 的未指定项目行都不得出现。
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

	// alice 不传 project_id：本部门 + 自己的未指定项目行，不含部门 B。
	rows, total, _, _, err = svc.List(ctx, alice, 0, 1, 50, "")
	if err != nil {
		t.Fatalf("alice list: %v", err)
	}
	ids = listIDs(rows)
	if total != 2 || !ids[artA.ID] || !ids[artG.ID] || ids[artB.ID] {
		t.Fatalf("alice list wrong scope: total=%d ids=%v", total, ids)
	}

	// alice 显式读部门 A：只有本部门行（未指定项目行不在项目过滤里）。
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

	// 跨项目直连读取（详情 / 下载共用 GetFor）：403，不存在仍 404。
	if _, err := svc.GetFor(ctx, bob, artA.ID); err == nil {
		t.Fatal("bob must not read dept-a artifact")
	} else {
		assertCode(t, err, apperrors.CodeForbidden)
	}
	if _, err := svc.GetFor(ctx, bob, artG.ID); err == nil {
		t.Fatal("bob must not read unassigned artifact of another creator")
	} else {
		assertCode(t, err, apperrors.CodeForbidden)
	}
	// 创建者读自己的未指定项目行：放行。
	if _, err := svc.GetFor(ctx, alice, artG.ID); err != nil {
		t.Fatalf("creator read own unassigned artifact: %v", err)
	}
	// 部门成员读本部门行：放行。
	if _, err := svc.GetFor(ctx, alice, artA.ID); err != nil {
		t.Fatalf("member read own dept artifact: %v", err)
	}
	// 超管放行。
	if _, err := svc.GetFor(ctx, admin, artA.ID); err != nil {
		t.Fatalf("admin read: %v", err)
	}
	// 不存在的物料：404。
	if _, err := svc.GetFor(ctx, admin, 424242); err == nil {
		t.Fatal("missing artifact must 404")
	} else {
		assertCode(t, err, apperrors.CodeNotFound)
	}

	// 非成员上传到部门 A：403（成员资格校验在 save 路径上）。
	if _, err := svc.Save(ctx, bob, deptA.ID, "pkg-intrude", "x.bin",
		"application/octet-stream", strings.NewReader("intrude"), 7); err == nil {
		t.Fatal("bob must not upload into dept-a")
	} else {
		assertCode(t, err, apperrors.CodeForbidden)
	}
}
