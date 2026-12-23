package dao

import (
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestTaskTypeBeforePagination(t *testing.T) {
	db, err := openTestSQLite(t, "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.RepositoryTask{}); err != nil {
		t.Fatal(err)
	}
	rows := []model.RepositoryTask{
		{RepositoryID: 11, Type: model.TaskTypeRepositorySync},
		{RepositoryID: 11, Type: model.TaskTypeRepositoryPublish},
		{RepositoryID: 11, Type: model.TaskTypeRepositorySync},
		{RepositoryID: 12, Type: model.TaskTypeRepositorySync},
		{RepositoryID: 11, Type: model.TaskTypeRepositoryCheck},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	repo := &TaskRepository{db: db}
	for i, want := range []uint64{rows[2].ID, rows[0].ID} {
		got, total, err := repo.ListByRepositoryType(t.Context(), 11, model.TaskTypeRepositorySync, i+1, 1)
		if err != nil || total != 2 || len(got) != 1 || got[0].ID != want {
			t.Fatalf("page %d total=%d rows=%v err=%v", i+1, total, got, err)
		}
	}
	got, total, err := repo.ListByRepository(t.Context(), 11, 1, 2)
	if err != nil || total != 4 || len(got) != 2 || got[0].ID != rows[4].ID {
		t.Fatalf("unfiltered total=%d rows=%v err=%v", total, got, err)
	}
}
