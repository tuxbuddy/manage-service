package dao

import (
	"context"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 旧控制面在库层保证部门名唯一（Project.Name uniqueIndex）。新版补回同样的判重：
// 大小写/空格不敏感，且更新自身时不算占用，否则双击提交会造出两个同名部门。
func TestNameTaken(t *testing.T) {
	gormDB, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.Project{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := &ProjectRepository{db: gormDB}
	ctx := context.Background()

	project := &model.Project{Name: "生产环境", EnName: "prod", OwnerID: 1}
	if err := gormDB.Create(project).Error; err != nil {
		t.Fatalf("seed project: %v", err)
	}

	cases := []struct {
		name      string
		excludeID uint64
		want      bool
	}{
		{"生产环境", 0, true},
		{" 生产环境 ", 0, true},
		{"生产环境", project.ID, false}, // 更新自身不算占用
		{"测试环境", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, err := repo.NameTaken(ctx, c.name, c.excludeID)
		if err != nil {
			t.Fatalf("NameTaken(%q,%d): %v", c.name, c.excludeID, err)
		}
		if got != c.want {
			t.Errorf("NameTaken(%q,%d) = %v, want %v", c.name, c.excludeID, got, c.want)
		}
	}
}

// 唯一索引兜底：绕过服务层判重直接写库也必须失败，避免并发双击穿透。
func TestProjectNameUniqueIndex(t *testing.T) {
	gormDB, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.Project{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := gormDB.Create(&model.Project{Name: "重复部门", OwnerID: 1}).Error; err != nil {
		t.Fatalf("first create: %v", err)
	}
	if err := gormDB.Create(&model.Project{Name: "重复部门", OwnerID: 2}).Error; err == nil {
		t.Fatal("duplicate project name was accepted, unique index missing")
	}
}
