package integration

import (
	"context"
	"testing"

	orgsvc "github.com/tuxbuddy/manage-service/internal/app/org"
)

// TestUpdateDepartmentRejectsBlankName 覆盖部门改名校验。
//
// 修复前 UpdateDepartment 直接把请求里的 name 写库：传 "  " 会成功，
// 部门名变成空白，组织树里出现一个看不见名字的节点。
func TestUpdateDepartmentRejectsBlankName(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := orgsvc.NewService()

	dept, err := svc.CreateDepartment(ctx, e.admin, "研发中心", 0, 1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := svc.UpdateDepartment(ctx, e.admin, dept.ID, blank, 0, 1); err == nil {
			t.Fatalf("blank name %q was accepted", blank)
		}
	}
	// 正常改名仍然可用，且首尾空白被裁掉。
	renamed, err := svc.UpdateDepartment(ctx, e.admin, dept.ID, "  研发一部  ", 0, 1)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if renamed.Name != "研发一部" {
		t.Fatalf("name = %q, want trimmed", renamed.Name)
	}
}

// TestDeleteDepartmentRejectsParentWithChildren 覆盖删父节点的保护。
//
// 修复前删父部门直接成功，子部门留在库里、parent_id 指向已删除的父节点，
// 组织树里成为孤儿：既不在根下，也挂不到任何父节点。
func TestDeleteDepartmentRejectsParentWithChildren(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := orgsvc.NewService()

	parent, err := svc.CreateDepartment(ctx, e.admin, "平台部", 0, 1)
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	child, err := svc.CreateDepartment(ctx, e.admin, "平台一组", parent.ID, 2)
	if err != nil {
		t.Fatalf("create child: %v", err)
	}

	if err := svc.DeleteDepartment(ctx, e.admin, parent.ID); err == nil {
		t.Fatal("deleted a department that still has children")
	}
	// 先删子再删父应当成功。
	if err := svc.DeleteDepartment(ctx, e.admin, child.ID); err != nil {
		t.Fatalf("delete child: %v", err)
	}
	if err := svc.DeleteDepartment(ctx, e.admin, parent.ID); err != nil {
		t.Fatalf("delete parent: %v", err)
	}
}
