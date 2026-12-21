package repository

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newUploadTestEnv 建独立库 + 管理员 + 项目，返回仓库服务。
// dsn 传 :memory: 或 WAL 文件路径（并发用例用文件库避免共享缓存锁）。
func newUploadTestEnv(t *testing.T, dsn string) (*Service, *model.User, uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: dsn}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{
			JWTSecret:            "unit-test-secret",
			TokenTTLHours:        1,
			AdminInitialPassword: "admin-test-pass",
		},
		Repository: conf.RepositoryConfig{PublishRoot: t.TempDir(), DownloadWorkers: 2},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	if _, err := authsvc.NewService().EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	project, err := projectsvc.NewService().Create(ctx, admin, "上传并发项目", "upload-cas", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return NewService(), admin, project.ID
}

// TestCompletePackageUploadConcurrentOnlyOneWins 并发 complete 同一仓库包
// 上传会话只有一个请求能抢到合并权，其余返回冲突，不产生重复包行。
func TestCompletePackageUploadConcurrentOnlyOneWins(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, filepath.Join(t.TempDir(), "repo-upload.db"))
	ctx := context.Background()
	repo, err := svc.Create(ctx, admin, projectID, CreateInput{
		Name: "upload-cas-repo", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/upload-cas",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	payload := []byte("fake-rpm-payload-0123456789")
	upload, err := svc.BeginPackageUpload(ctx, admin, repo.ID, PackageUploadInput{
		Filename: "nginx-1.24.0-1.el9.x86_64.rpm", Size: int64(len(payload)), ChunkSize: 8,
	})
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	for index, start := 0, 0; start < len(payload); index, start = index+1, start+8 {
		end := start + 8
		if end > len(payload) {
			end = len(payload)
		}
		if _, err := svc.PutPackageChunk(ctx, admin, repo.ID, upload.ID, index, payload[start:end]); err != nil {
			t.Fatalf("chunk %d: %v", index, err)
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.CompletePackageUpload(ctx, admin, repo.ID, upload.ID)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	success, conflict := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			success++
		case strings.Contains(err.Error(), "already completed"):
			conflict++
		default:
			t.Fatalf("unexpected complete error: %v", err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("success=%d conflict=%d, want 1/1", success, conflict)
	}
	var count int64
	if err := db.GetDB().Model(&model.RepositoryPackage{}).Where("repository_id = ?", repo.ID).Count(&count).Error; err != nil {
		t.Fatalf("count packages: %v", err)
	}
	if count != 1 {
		t.Fatalf("package rows = %d, want 1", count)
	}
}

// TestCompletePackageUploadReleasesClaimOnFailure 合并失败（分片总字节与声明
// 不符）必须把会话退回 open，补齐分片后可重试成功。
func TestCompletePackageUploadReleasesClaimOnFailure(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()
	repo, err := svc.Create(ctx, admin, projectID, CreateInput{
		Name: "upload-retry-repo", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/upload-retry",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	upload, err := svc.BeginPackageUpload(ctx, admin, repo.ID, PackageUploadInput{
		Filename: "nginx-1.24.0-1.el9.x86_64.rpm", Size: 8, ChunkSize: 4,
	})
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	if _, err := svc.PutPackageChunk(ctx, admin, repo.ID, upload.ID, 0, []byte("abcd")); err != nil {
		t.Fatalf("chunk 0: %v", err)
	}
	if _, err := svc.PutPackageChunk(ctx, admin, repo.ID, upload.ID, 1, []byte("ef")); err != nil {
		t.Fatalf("chunk 1: %v", err)
	}
	if _, err := svc.CompletePackageUpload(ctx, admin, repo.ID, upload.ID); err == nil {
		t.Fatal("complete with short chunks succeeded")
	}
	stored, err := svc.GetPackageUpload(ctx, admin, repo.ID, upload.ID)
	if err != nil {
		t.Fatalf("get upload: %v", err)
	}
	if stored.Status != model.RepositoryUploadStatusOpen {
		t.Fatalf("upload status after failure = %q, want %q", stored.Status, model.RepositoryUploadStatusOpen)
	}
	if _, err := svc.PutPackageChunk(ctx, admin, repo.ID, upload.ID, 1, []byte("efgh")); err != nil {
		t.Fatalf("replace chunk 1: %v", err)
	}
	pkg, err := svc.CompletePackageUpload(ctx, admin, repo.ID, upload.ID)
	if err != nil || pkg.Size != 8 {
		t.Fatalf("retry complete = %+v err %v", pkg, err)
	}
	stored, err = svc.GetPackageUpload(ctx, admin, repo.ID, upload.ID)
	if err != nil {
		t.Fatalf("get upload after retry: %v", err)
	}
	if stored.Status != model.RepositoryUploadStatusCompleted {
		t.Fatalf("upload status after retry = %q, want %q", stored.Status, model.RepositoryUploadStatusCompleted)
	}
}

// TestRepositoryUploadClaimCompletionIsExclusive 合并权抢占的 CAS 语义：
// 同一会话第二次抢占必须失败，释放后可再次抢占。
func TestRepositoryUploadClaimCompletionIsExclusive(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()
	repo, err := svc.Create(ctx, admin, projectID, CreateInput{
		Name: "upload-claim-repo", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/upload-claim",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	upload, err := svc.BeginPackageUpload(ctx, admin, repo.ID, PackageUploadInput{
		Filename: "demo-1.0-1.x86_64.rpm", Size: 4, ChunkSize: 4,
	})
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	uploads := dao.NewRepositoryUploadRepository()
	first, err := uploads.ClaimCompletion(ctx, upload.ID, time.Now().UTC())
	if err != nil || !first {
		t.Fatalf("first claim = %v err %v, want true", first, err)
	}
	second, err := uploads.ClaimCompletion(ctx, upload.ID, time.Now().UTC())
	if err != nil || second {
		t.Fatalf("second claim = %v err %v, want false", second, err)
	}
	released, err := uploads.ReleaseCompletion(ctx, upload.ID, time.Now().UTC())
	if err != nil || !released {
		t.Fatalf("release = %v err %v, want true", released, err)
	}
	third, err := uploads.ClaimCompletion(ctx, upload.ID, time.Now().UTC())
	if err != nil || !third {
		t.Fatalf("claim after release = %v err %v, want true", third, err)
	}
}

// TestSetPackageUploadPausedGuardsCompleting 合并中（completing）的上传会话
// 不能被暂停/恢复覆盖回 open/paused；普通暂停/恢复保持原有语义。
func TestSetPackageUploadPausedGuardsCompleting(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()
	repo, err := svc.Create(ctx, admin, projectID, CreateInput{
		Name: "upload-pause-repo", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/upload-pause",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	upload, err := svc.BeginPackageUpload(ctx, admin, repo.ID, PackageUploadInput{
		Filename: "demo-1.0-1.x86_64.rpm", Size: 4, ChunkSize: 4,
	})
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	paused, err := svc.SetPackageUploadPaused(ctx, admin, repo.ID, upload.ID, true)
	if err != nil || paused.Status != model.RepositoryUploadStatusPaused {
		t.Fatalf("pause = %+v err %v", paused, err)
	}
	resumed, err := svc.SetPackageUploadPaused(ctx, admin, repo.ID, upload.ID, false)
	if err != nil || resumed.Status != model.RepositoryUploadStatusOpen {
		t.Fatalf("resume = %+v err %v", resumed, err)
	}

	uploads := dao.NewRepositoryUploadRepository()
	claimed, err := uploads.ClaimCompletion(ctx, upload.ID, time.Now().UTC())
	if err != nil || !claimed {
		t.Fatalf("claim completion = %v err %v", claimed, err)
	}
	if _, err := svc.SetPackageUploadPaused(ctx, admin, repo.ID, upload.ID, true); err == nil {
		t.Fatal("pause succeeded while upload is completing")
	}
	stored, err := svc.GetPackageUpload(ctx, admin, repo.ID, upload.ID)
	if err != nil {
		t.Fatalf("get upload: %v", err)
	}
	if stored.Status != model.RepositoryUploadStatusCompleting {
		t.Fatalf("upload status = %q, want %q (completing must not be overwritten)",
			stored.Status, model.RepositoryUploadStatusCompleting)
	}
	if ok, err := uploads.SetPaused(ctx, upload.ID, false, time.Now().UTC()); err != nil || ok {
		t.Fatalf("direct SetPaused on completing = %v err %v, want false", ok, err)
	}
}
