package dao

import (
	"context"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 部门标识是区分同名部门的唯一依据，必须大小写不敏感地判重，且更新时排除自身。
func TestEnNameTaken(t *testing.T) {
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
		enName    string
		excludeID uint64
		want      bool
	}{
		{"prod", 0, true},
		{"PROD", 0, true},
		{"  prod  ", 0, true},
		{"prod", project.ID, false}, // 更新自身不算占用
		{"dev", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, err := repo.EnNameTaken(ctx, c.enName, c.excludeID)
		if err != nil {
			t.Fatalf("EnNameTaken(%q,%d): %v", c.enName, c.excludeID, err)
		}
		if got != c.want {
			t.Errorf("EnNameTaken(%q,%d) = %v, want %v", c.enName, c.excludeID, got, c.want)
		}
	}
}
