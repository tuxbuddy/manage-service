package dao

import (
	"context"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 删除用户必须级联清理部门成员与路径级权限，否则会留下「幽灵成员」。
func TestDeleteUserCascadesMembershipAndPermissions(t *testing.T) {
	gormDB, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.User{}, &model.Project{}, &model.ProjectMember{}, &model.UserPermission{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := &UserRepository{db: gormDB}
	ctx := context.Background()

	user := &model.User{Username: "dt-cascade", PasswordHash: "x", DisplayName: "cascade"}
	if err := gormDB.Create(user).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	other := &model.User{Username: "dt-keep", PasswordHash: "x", DisplayName: "keep"}
	if err := gormDB.Create(other).Error; err != nil {
		t.Fatalf("seed other user: %v", err)
	}
	project := &model.Project{Name: "p", EnName: "p"}
	if err := gormDB.Create(project).Error; err != nil {
		t.Fatalf("seed project: %v", err)
	}
	members := []*model.ProjectMember{
		{ProjectID: project.ID, UserID: user.ID, Role: "member"},
		{ProjectID: project.ID, UserID: other.ID, Role: "admin"},
	}
	if err := gormDB.Create(&members).Error; err != nil {
		t.Fatalf("seed members: %v", err)
	}
	perms := []*model.UserPermission{
		{UserID: user.ID, Path: "/manage/*", Actions: "read,write"},
		{UserID: other.ID, Path: "/manage/*", Actions: "read"},
	}
	if err := gormDB.Create(&perms).Error; err != nil {
		t.Fatalf("seed permissions: %v", err)
	}

	if err := repo.Delete(ctx, user.ID); err != nil {
		t.Fatalf("delete user: %v", err)
	}

	var memberCount int64
	gormDB.Model(&model.ProjectMember{}).Where("user_id = ?", user.ID).Count(&memberCount)
	if memberCount != 0 {
		t.Errorf("deleted user still has %d project membership(s)", memberCount)
	}
	var permCount int64
	gormDB.Model(&model.UserPermission{}).Where("user_id = ?", user.ID).Count(&permCount)
	if permCount != 0 {
		t.Errorf("deleted user still has %d permission override(s)", permCount)
	}
	// 其他用户的数据不能被误删。
	var keepMembers, keepPerms int64
	gormDB.Model(&model.ProjectMember{}).Where("user_id = ?", other.ID).Count(&keepMembers)
	gormDB.Model(&model.UserPermission{}).Where("user_id = ?", other.ID).Count(&keepPerms)
	if keepMembers != 1 || keepPerms != 1 {
		t.Errorf("other user data removed: members=%d perms=%d, want 1/1", keepMembers, keepPerms)
	}
}
