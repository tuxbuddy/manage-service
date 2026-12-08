package dao

import (
	"context"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 仓库删除时必须级联清理 AI 分析历史，否则问答全文会永久留成孤儿数据。
func TestDeleteRepositoryAIAnalysesByRepository(t *testing.T) {
	gormDB, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.RepositoryAIAnalysis{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := &RepositoryAIRepository{db: gormDB}
	ctx := context.Background()

	rows := []*model.RepositoryAIAnalysis{
		{RepositoryID: 11, ProjectID: 1, UserID: 1, Question: "q11", Answer: "a11"},
		{RepositoryID: 11, ProjectID: 1, UserID: 1, Question: "q11b", Answer: "a11b"},
		{RepositoryID: 12, ProjectID: 1, UserID: 1, Question: "q12", Answer: "a12"},
	}
	if err := gormDB.Create(&rows).Error; err != nil {
		t.Fatalf("seed analyses: %v", err)
	}

	if err := repo.DeleteByRepository(ctx, 11); err != nil {
		t.Fatalf("delete by repository: %v", err)
	}

	var deleted int64
	gormDB.Model(&model.RepositoryAIAnalysis{}).Where("repository_id = ?", 11).Count(&deleted)
	if deleted != 0 {
		t.Errorf("repository 11 still has %d analyses", deleted)
	}
	var kept int64
	gormDB.Model(&model.RepositoryAIAnalysis{}).Where("repository_id = ?", 12).Count(&kept)
	if kept != 1 {
		t.Errorf("repository 12 analyses = %d, want 1 (other repos must not be touched)", kept)
	}
}
