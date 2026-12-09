package integration

import (
	"context"
	"testing"

	orgsvc "github.com/tuxbuddy/manage-service/internal/app/org"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

func wantError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q, got nil", want)
	}
	if got := apperrors.MessageOf(err); got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

// TestBusinessHierarchyTrimsAndValidates 覆盖业务层级新增的名称裁剪、父节点校验与重名。
//
// 修复前三处都能写库：名称首尾空白原样入库（更新接口却会裁剪）、不存在的 parent_id
// 直接落库成为孤儿、同名节点可无限重复。
func TestBusinessHierarchyTrimsAndValidates(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := orgsvc.NewService()

	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := svc.CreateBusiness(ctx, e.admin, e.project.ID, orgsvc.BusinessInput{Name: blank}); err == nil {
			t.Fatalf("blank name %q was accepted", blank)
		}
	}

	_, err := svc.CreateBusiness(ctx, e.admin, e.project.ID,
		orgsvc.BusinessInput{Name: "孤儿", ParentID: 999999, Level: 2})
	wantError(t, err, "parent business hierarchy not found")

	parent, err := svc.CreateBusiness(ctx, e.admin, e.project.ID,
		orgsvc.BusinessInput{Name: "  研发中心  ", Responser: "  张三  "})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	if parent.Name != "研发中心" || parent.Responser != "张三" {
		t.Fatalf("name/responser not trimmed: %q / %q", parent.Name, parent.Responser)
	}
	// 层级由父节点推导：客户端即使传 level=9 也不能伪造层深。
	if parent.Level != 1 {
		t.Fatalf("root level = %d, want 1", parent.Level)
	}
	child, err := svc.CreateBusiness(ctx, e.admin, e.project.ID,
		orgsvc.BusinessInput{Name: "研发一组", ParentID: parent.ID, Level: 9})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if child.Level != 2 {
		t.Fatalf("child level = %d, want 2 (derived from parent)", child.Level)
	}

	_, err = svc.CreateBusiness(ctx, e.admin, e.project.ID,
		orgsvc.BusinessInput{Name: "研发一组", ParentID: parent.ID})
	wantError(t, err, "business hierarchy name already exists")

	// 同名但不同父节点是合法结构。
	if _, err := svc.CreateBusiness(ctx, e.admin, e.project.ID, orgsvc.BusinessInput{Name: "研发一组"}); err != nil {
		t.Fatalf("same name under another parent should be allowed: %v", err)
	}

	// 有下级节点时不能删父节点，否则子节点 parent_id 指向已删记录成为孤儿。
	wantError(t, svc.DeleteBusiness(ctx, e.admin, parent.ID),
		"business hierarchy still has child nodes; delete them first")
	if err := svc.DeleteBusiness(ctx, e.admin, child.ID); err != nil {
		t.Fatalf("delete child: %v", err)
	}
	if err := svc.DeleteBusiness(ctx, e.admin, parent.ID); err != nil {
		t.Fatalf("delete parent: %v", err)
	}
}

// TestBusinessHierarchyRejectsCrossProjectParent 上级节点必须属于同一项目。
func TestBusinessHierarchyRejectsCrossProjectParent(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := orgsvc.NewService()

	other := &model.Project{Name: "other", OwnerID: e.admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, other,
		&model.ProjectMember{UserID: e.admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	foreign, err := svc.CreateBusiness(ctx, e.admin, other.ID, orgsvc.BusinessInput{Name: "他项目节点"})
	if err != nil {
		t.Fatalf("create foreign node: %v", err)
	}
	_, err = svc.CreateBusiness(ctx, e.admin, e.project.ID,
		orgsvc.BusinessInput{Name: "跨项目子节点", ParentID: foreign.ID})
	wantError(t, err, "parent business hierarchy not found")
}

// TestBusinessHierarchyUpdateGuards 覆盖更新时的自引用、成环与重名。
func TestBusinessHierarchyUpdateGuards(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := orgsvc.NewService()

	root, err := svc.CreateBusiness(ctx, e.admin, e.project.ID, orgsvc.BusinessInput{Name: "总部"})
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	child, err := svc.CreateBusiness(ctx, e.admin, e.project.ID,
		orgsvc.BusinessInput{Name: "分部", ParentID: root.ID})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	sibling, err := svc.CreateBusiness(ctx, e.admin, e.project.ID, orgsvc.BusinessInput{Name: "兄弟"})
	if err != nil {
		t.Fatalf("create sibling: %v", err)
	}

	_, err = svc.UpdateBusiness(ctx, e.admin, root.ID, orgsvc.BusinessInput{Name: "总部", ParentID: root.ID})
	wantError(t, err, "business hierarchy cannot be its own parent")

	_, err = svc.UpdateBusiness(ctx, e.admin, root.ID, orgsvc.BusinessInput{Name: "总部", ParentID: child.ID})
	wantError(t, err, "parent business hierarchy would create a cycle")

	_, err = svc.UpdateBusiness(ctx, e.admin, sibling.ID, orgsvc.BusinessInput{Name: "总部"})
	wantError(t, err, "business hierarchy name already exists")

	// 改自己的名字（排除自身）与裁剪必须正常。
	renamed, err := svc.UpdateBusiness(ctx, e.admin, sibling.ID, orgsvc.BusinessInput{Name: "  兄弟部门  "})
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if renamed.Name != "兄弟部门" {
		t.Fatalf("name = %q, want trimmed", renamed.Name)
	}
}

// TestDepartmentTreeTrimsAndValidates 覆盖部门的名称裁剪、父节点校验、重名与删父保护。
func TestDepartmentTreeTrimsAndValidates(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := orgsvc.NewService()

	for _, blank := range []string{"", "   "} {
		if _, err := svc.CreateDepartment(ctx, e.admin, blank, 0, 0); err == nil {
			t.Fatalf("blank name %q was accepted", blank)
		}
	}
	_, err := svc.CreateDepartment(ctx, e.admin, "孤儿部门", 999999, 2)
	wantError(t, err, "parent department not found")

	parent, err := svc.CreateDepartment(ctx, e.admin, "  平台部  ", 0, 0)
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	if parent.Name != "平台部" || parent.Level != 1 {
		t.Fatalf("parent name/level = %q/%d", parent.Name, parent.Level)
	}
	child, err := svc.CreateDepartment(ctx, e.admin, "平台一组", parent.ID, 9)
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if child.Level != 2 {
		t.Fatalf("child level = %d, want 2", child.Level)
	}

	_, err = svc.CreateDepartment(ctx, e.admin, "平台一组", parent.ID, 0)
	wantError(t, err, "department name already exists")
	if _, err := svc.CreateDepartment(ctx, e.admin, "平台一组", 0, 0); err != nil {
		t.Fatalf("same name at root should be allowed: %v", err)
	}

	wantError(t, svc.DeleteDepartment(ctx, e.admin, parent.ID),
		"department still has child departments; delete them first")
}

// TestDepartmentUpdateGuards 覆盖部门更新时的自引用、成环与重名。
func TestDepartmentUpdateGuards(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := orgsvc.NewService()

	root, err := svc.CreateDepartment(ctx, e.admin, "技术中心", 0, 0)
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	child, err := svc.CreateDepartment(ctx, e.admin, "前端组", root.ID, 0)
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	other, err := svc.CreateDepartment(ctx, e.admin, "后端组", 0, 0)
	if err != nil {
		t.Fatalf("create other: %v", err)
	}

	_, err = svc.UpdateDepartment(ctx, e.admin, root.ID, "技术中心", root.ID, 0)
	wantError(t, err, "department cannot be its own parent")

	_, err = svc.UpdateDepartment(ctx, e.admin, root.ID, "技术中心", child.ID, 0)
	wantError(t, err, "parent department would create a cycle")

	// 把另一个部门挪到「技术中心」下，与已存在的同名子部门冲突。
	_, err = svc.UpdateDepartment(ctx, e.admin, other.ID, "前端组", root.ID, 0)
	wantError(t, err, "department name already exists")

	renamed, err := svc.UpdateDepartment(ctx, e.admin, child.ID, "  前端一组  ", root.ID, 0)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if renamed.Name != "前端一组" || renamed.Level != 2 {
		t.Fatalf("name/level = %q/%d, want 前端一组/2", renamed.Name, renamed.Level)
	}
}
