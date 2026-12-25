package dao

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestLastSyncSQLiteTimestamp(t *testing.T) {
	db, err := openTestSQLite(t, "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.RepositoryTask{}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 3, 12, 0, 0, 123456000, time.UTC)
	finished := func(offset time.Duration) *time.Time {
		t := now.Add(offset)
		return &t
	}
	rows := []model.RepositoryTask{
		{RepositoryID: 7, Type: model.TaskTypeRepositorySync, Status: model.TaskStatusSuccess, FinishedAt: finished(0)},
		{RepositoryID: 7, Type: model.TaskTypeRepositorySync, Status: model.TaskStatusSuccess, FinishedAt: finished(-time.Hour)},
		{RepositoryID: 7, Type: model.TaskTypeRepositoryPublish, Status: model.TaskStatusSuccess, FinishedAt: finished(0)},
		{RepositoryID: 7, Type: model.TaskTypeRepositorySync, Status: model.TaskStatusFailed, FinishedAt: finished(time.Hour)},
		{RepositoryID: 8, Type: model.TaskTypeRepositorySync, Status: model.TaskStatusPending},
		{RepositoryID: 9, Type: model.TaskTypeRepositorySync, Status: model.TaskStatusSuccess, FinishedAt: finished(0)},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	r := &RepositoryStatsRepository{db: db}
	got, err := r.LastSync(t.Context(), []uint64{7, 8})
	if err != nil || len(got) != 1 || !got[7].Equal(now) {
		t.Fatalf("last sync=%v err=%v", got, err)
	}
}
