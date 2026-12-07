package integration

import (
	"context"
	"testing"
	"time"

	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRepositoryReportingEndpoints(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	view, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "report-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/report",
	})
	if err != nil {
		t.Fatal(err)
	}

	pkg := &model.RepositoryPackage{
		RepositoryID: view.ID, Name: "demo", Version: "1.0", Release: "1", Arch: "x86_64",
	}
	if err := dao.NewPackageRepository().Create(ctx, pkg); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.ValidationReport(ctx, e.admin, view.ID)
	if err != nil || len(rows) != 1 || rows[0].Issues == "" {
		t.Fatalf("validation = %+v err=%v", rows, err)
	}
	if err := svc.SetQuarantine(ctx, e.admin, view.ID, pkg.ID, true, "bad checksum"); err != nil {
		t.Fatal(err)
	}
	history, err := svc.QuarantineHistory(ctx, e.admin, view.ID, 10)
	if err != nil || len(history) != 1 || history[0].ReleasedAt != nil {
		t.Fatalf("history = %+v err=%v", history, err)
	}
	if err := svc.SetQuarantine(ctx, e.admin, view.ID, pkg.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	history, err = svc.QuarantineHistory(ctx, e.admin, view.ID, 10)
	if err != nil || len(history) != 1 || history[0].ReleasedAt == nil {
		t.Fatalf("released history = %+v err=%v", history, err)
	}

	task := &model.RepositoryTask{RepositoryID: view.ID, Type: "repository_sync",
		Status: model.TaskStatusSuccess, Summary: "ok", CreatedAt: time.Now().UTC()}
	if err := dao.NewTaskRepository().Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := dao.NewTaskLogRepository().Create(ctx, &model.RepositoryTaskLog{
		RepositoryID: view.ID, TaskID: task.ID, Level: "info", Message: "hello",
	}); err != nil {
		t.Fatal(err)
	}
	logs, err := svc.TaskLogs(ctx, e.admin, view.ID, task.ID)
	if err != nil || len(logs) != 1 || logs[0].Message != "hello" {
		t.Fatalf("logs = %+v err=%v", logs, err)
	}

	upload := &model.RepositoryUpload{RepositoryID: view.ID, Filename: "demo.rpm", Size: 3,
		ChunkSize: 3, TotalChunks: 1, Status: "open", CreatedAt: time.Now().UTC()}
	if err := dao.NewRepositoryUploadRepository().Create(ctx, upload); err != nil {
		t.Fatal(err)
	}
	if err := dao.NewRepositoryUploadRepository().PutChunk(ctx, &model.RepositoryUploadChunk{
		UploadID: upload.ID, Index: 0, Size: 3, Path: "/tmp/demo",
	}); err != nil {
		t.Fatal(err)
	}
	loaded, chunks, err := svc.PackageUploadChunks(ctx, e.admin, view.ID, upload.ID)
	if err != nil || loaded.ID != upload.ID || len(chunks) != 1 {
		t.Fatalf("chunks = %+v/%d err=%v", loaded, len(chunks), err)
	}
}
