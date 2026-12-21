package artifact

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setup 每用例独立内存库 + 临时制品根目录。
func setup(t *testing.T) *Service {
	t.Helper()
	return setupWithDSN(t, ":memory:")
}

// setupWithDSN 指定库 DSN 建立独立服务；并发用例用 WAL 文件库避免共享缓存锁。
func setupWithDSN(t *testing.T, dsn string) *Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: dsn}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Artifact: conf.ArtifactConfig{
			Root: t.TempDir(), MaxBytes: 1 << 20, ChunkBytes: 1 << 16,
			RetentionHours: 168, UploadGraceHours: 24,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	return NewService()
}

// expiredArtifact 造一行已过期的节点制品 + 对应 CAS 文件。
func expiredArtifact(t *testing.T, svc *Service, sha string, expiry time.Time) *model.Artifact {
	t.Helper()
	path := filepath.Join(svc.root, "objects", sha[:2], sha)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir cas dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatalf("write cas file: %v", err)
	}
	row := &model.Artifact{
		Name: "flamegraph", Filename: "cpu.svg", SHA256: sha, Size: int64(len("payload")),
		StoragePath: path, Source: artifactSourceAgent, ExpiresAt: &expiry,
		CreatedAt: expiry.Add(-time.Hour),
	}
	if err := dao.NewArtifactRepository().Create(context.Background(), row); err != nil {
		t.Fatalf("create artifact: %v", err)
	}
	return row
}

// TestSaveSetsExpiryByOwnership 归属决定是否带过期时刻：
// 节点侧制品带过期时刻，人工运维物料不带。
func TestSaveSetsExpiryByOwnership(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()

	agentArtifact, err := svc.SaveAgentArtifact(ctx, &model.User{Username: "agent-7"}, 0,
		"flamegraph", "cpu.svg", "image/svg+xml",
		strings.NewReader("agent-bytes"), int64(len("agent-bytes")))
	if err != nil {
		t.Fatalf("save agent artifact: %v", err)
	}
	if agentArtifact.Source != artifactSourceAgent {
		t.Fatalf("agent artifact source = %q, want %q", agentArtifact.Source, artifactSourceAgent)
	}
	if agentArtifact.ExpiresAt == nil {
		t.Fatal("agent artifact must carry an expiry")
	}
	if want := time.Now().UTC().Add(168 * time.Hour); agentArtifact.ExpiresAt.Sub(want).Abs() > time.Minute {
		t.Fatalf("expiry = %v, want ~%v", agentArtifact.ExpiresAt, want)
	}

	// 超管身份：本用例只验证过期语义，上传面写权限（issue #79）另有专测。
	operatorArtifact, err := svc.Save(ctx,
		&model.User{ID: 42, Username: "alice", IsSuperAdmin: true}, 0,
		"upgrade", "pkg.tar.gz", "application/gzip",
		strings.NewReader("operator-bytes"), int64(len("operator-bytes")))
	if err != nil {
		t.Fatalf("save operator artifact: %v", err)
	}
	if operatorArtifact.Source != artifactSourceOperator {
		t.Fatalf("operator artifact source = %q, want %q",
			operatorArtifact.Source, artifactSourceOperator)
	}
	if operatorArtifact.ExpiresAt != nil {
		t.Fatalf("operator material must not expire, got %v", operatorArtifact.ExpiresAt)
	}
}

// TestSweepDeletesExpiredArtifactAndCASFile 过期制品的「行 + CAS 文件」都被删。
func TestSweepDeletesExpiredArtifactAndCASFile(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Hour)
	row := expiredArtifact(t, svc, "shaexpired01", past)

	res, err := svc.sweepOnce(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.ArtifactsDeleted != 1 {
		t.Fatalf("artifacts deleted = %d, want 1", res.ArtifactsDeleted)
	}
	if _, err := dao.NewArtifactRepository().GetByID(ctx, row.ID); err == nil {
		t.Fatal("expired artifact row still present")
	}
	if _, err := os.Stat(row.StoragePath); !os.IsNotExist(err) {
		t.Fatalf("cas file still present: %v", err)
	}
}

// TestSweepKeepsArtifactSharedBySameSHA 同 sha 的 CAS 文件被多行共享时，
// 删掉过期行后文件必须保留（引用计数）。
func TestSweepKeepsArtifactSharedBySameSHA(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Hour)
	row := expiredArtifact(t, svc, "shashared001", past)

	// 同一 sha 的另一条仍在有效期内的人工物料。
	keep := &model.Artifact{Name: "upgrade", Filename: "pkg.tar.gz", SHA256: row.SHA256,
		Size: 7, StoragePath: row.StoragePath, Source: artifactSourceOperator,
		CreatedAt: time.Now().UTC()}
	if err := dao.NewArtifactRepository().Create(ctx, keep); err != nil {
		t.Fatalf("create shared artifact: %v", err)
	}

	res, err := svc.sweepOnce(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.ArtifactsDeleted != 1 {
		t.Fatalf("artifacts deleted = %d, want 1", res.ArtifactsDeleted)
	}
	if _, err := dao.NewArtifactRepository().GetByID(ctx, keep.ID); err != nil {
		t.Fatalf("live artifact row removed: %v", err)
	}
	if _, err := os.Stat(row.StoragePath); err != nil {
		t.Fatalf("shared cas file removed: %v", err)
	}
}

// TestSweepRespectsDiagnosisDownloadWindow 诊断结果仍在下载保障窗口内时，
// 制品不得被删；窗口过期后才可以回收。
func TestSweepRespectsDiagnosisDownloadWindow(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Hour)
	row := expiredArtifact(t, svc, "shadiag00001", past)

	finished := time.Now().UTC()
	task := &model.DiagnosisTask{
		ProjectID: 1, AgentID: 1, Template: model.DiagnosisTemplateCPUProfile,
		Status: model.DiagnosisTaskSucceeded, ArtifactID: row.ID, ArtifactTTLHours: 72,
		FinishedAt: &finished, CreatedAt: finished,
	}
	if err := dao.NewDiagnosisRepository().Create(ctx, task); err != nil {
		t.Fatalf("create diagnosis task: %v", err)
	}

	res, err := svc.sweepOnce(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.ArtifactsDeleted != 0 || res.ArtifactsKept != 1 {
		t.Fatalf("deleted=%d kept=%d, want 0/1", res.ArtifactsDeleted, res.ArtifactsKept)
	}
	if _, err := dao.NewArtifactRepository().GetByID(ctx, row.ID); err != nil {
		t.Fatalf("referenced artifact row removed: %v", err)
	}
	if _, err := os.Stat(row.StoragePath); err != nil {
		t.Fatalf("referenced cas file removed: %v", err)
	}

	// 下载保障窗口已过（finished_at + ttl < now）→ 可回收。
	stale := time.Now().UTC().Add(-100 * time.Hour)
	if err := db.GetDB().Model(&model.DiagnosisTask{}).Where("id = ?", task.ID).
		UpdateColumn("finished_at", stale).Error; err != nil {
		t.Fatalf("age diagnosis task: %v", err)
	}
	res, err = svc.sweepOnce(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.ArtifactsDeleted != 1 {
		t.Fatalf("artifacts deleted = %d, want 1", res.ArtifactsDeleted)
	}
	if _, err := os.Stat(row.StoragePath); !os.IsNotExist(err) {
		t.Fatalf("cas file still present: %v", err)
	}
}

// TestSweepRemovesStaleUploadSession 停滞的上传会话被回收：
// 临时分片目录 + 会话行都删；新鲜的会话保留。
func TestSweepRemovesStaleUploadSession(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()
	repo := dao.NewArtifactRepository()

	stale := &model.ArtifactUpload{Name: "big", Filename: "big.bin", Size: 10,
		ChunkSize: 5, TotalChunks: 2, Status: uploadStatusOpen,
		CreatedAt: time.Now().UTC().Add(-48 * time.Hour)}
	if err := repo.CreateUpload(ctx, stale); err != nil {
		t.Fatalf("create stale upload: %v", err)
	}
	if err := os.MkdirAll(svc.uploadDir(stale.ID), 0o755); err != nil {
		t.Fatalf("mkdir upload dir: %v", err)
	}
	chunkPath := filepath.Join(svc.uploadDir(stale.ID), "000000.part")
	if err := os.WriteFile(chunkPath, []byte("chunk"), 0o644); err != nil {
		t.Fatalf("write chunk: %v", err)
	}

	fresh := &model.ArtifactUpload{Name: "small", Filename: "small.bin", Size: 4,
		ChunkSize: 4, TotalChunks: 1, Status: uploadStatusOpen, CreatedAt: time.Now().UTC()}
	if err := repo.CreateUpload(ctx, fresh); err != nil {
		t.Fatalf("create fresh upload: %v", err)
	}

	// 把停滞会话的 updated_at 推到宽限期之前。
	if err := db.GetDB().Model(&model.ArtifactUpload{}).Where("id = ?", stale.ID).
		UpdateColumn("updated_at", time.Now().UTC().Add(-48*time.Hour)).Error; err != nil {
		t.Fatalf("age stale upload: %v", err)
	}

	res, err := svc.sweepOnce(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.UploadsDeleted != 1 {
		t.Fatalf("uploads deleted = %d, want 1", res.UploadsDeleted)
	}
	if _, err := repo.GetUpload(ctx, stale.ID); err == nil {
		t.Fatal("stale upload row still present")
	}
	if _, err := os.Stat(svc.uploadDir(stale.ID)); !os.IsNotExist(err) {
		t.Fatalf("stale upload dir still present: %v", err)
	}
	if _, err := repo.GetUpload(ctx, fresh.ID); err != nil {
		t.Fatalf("fresh upload removed: %v", err)
	}
}

// TestSweepRemovesStaleTempFiles 崩溃残留的临时文件被清理，新文件保留。
func TestSweepRemovesStaleTempFiles(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()
	tmpDir := filepath.Join(svc.root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("mkdir tmp: %v", err)
	}
	old := filepath.Join(tmpDir, "upload-crashed")
	if err := os.WriteFile(old, []byte("x"), 0o644); err != nil {
		t.Fatalf("write stale tmp: %v", err)
	}
	oldTime := time.Now().UTC().Add(-48 * time.Hour)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	fresh := filepath.Join(tmpDir, "upload-running")
	if err := os.WriteFile(fresh, []byte("y"), 0o644); err != nil {
		t.Fatalf("write fresh tmp: %v", err)
	}

	res, err := svc.sweepOnce(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.TempFilesRemoved != 1 {
		t.Fatalf("temp files removed = %d, want 1", res.TempFilesRemoved)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("stale tmp file still present: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh tmp file removed: %v", err)
	}
}

// TestCompleteUploadConcurrentOnlyOneWins 并发 complete 同一会话只有一个请求
// 能抢到合并权，其余返回冲突；不得产生重复制品行。
func TestCompleteUploadConcurrentOnlyOneWins(t *testing.T) {
	svc := setupWithDSN(t, filepath.Join(t.TempDir(), "artifact.db"))
	ctx := context.Background()
	admin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}
	upload, err := svc.BeginUpload(ctx, admin, 0, "concurrent", "blob.bin", 10, 4)
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	for index, chunk := range [][]byte{[]byte("0123"), []byte("4567"), []byte("89")} {
		if _, err := svc.PutChunk(ctx, admin, upload.ID, index, chunk); err != nil {
			t.Fatalf("put chunk %d: %v", index, err)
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
			_, err := svc.CompleteUpload(ctx, admin, upload.ID, "assembled")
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
	if err := db.GetDB().Model(&model.Artifact{}).Count(&count).Error; err != nil {
		t.Fatalf("count artifacts: %v", err)
	}
	if count != 1 {
		t.Fatalf("artifact rows = %d, want 1", count)
	}
}

// TestCompleteUploadReleasesClaimOnFailure 合并失败（分片总大小与声明不符）
// 必须把会话退回 open，补齐分片后可重试成功。
func TestCompleteUploadReleasesClaimOnFailure(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()
	admin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}
	upload, err := svc.BeginUpload(ctx, admin, 0, "retry", "blob.bin", 10, 4)
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	for index, chunk := range [][]byte{[]byte("0123"), []byte("4567"), []byte("8")} {
		if _, err := svc.PutChunk(ctx, admin, upload.ID, index, chunk); err != nil {
			t.Fatalf("put chunk %d: %v", index, err)
		}
	}
	if _, err := svc.CompleteUpload(ctx, admin, upload.ID, "assembled"); err == nil {
		t.Fatal("complete with short chunks succeeded")
	}
	stored, err := svc.GetUpload(ctx, admin, upload.ID)
	if err != nil {
		t.Fatalf("get upload: %v", err)
	}
	if stored.Status != uploadStatusOpen {
		t.Fatalf("upload status after failure = %q, want %q", stored.Status, uploadStatusOpen)
	}
	if _, err := svc.PutChunk(ctx, admin, upload.ID, 2, []byte("89")); err != nil {
		t.Fatalf("replace chunk 2: %v", err)
	}
	artifact, err := svc.CompleteUpload(ctx, admin, upload.ID, "assembled")
	if err != nil || artifact.Size != 10 {
		t.Fatalf("retry complete = %+v err %v", artifact, err)
	}
	stored, err = svc.GetUpload(ctx, admin, upload.ID)
	if err != nil {
		t.Fatalf("get upload after retry: %v", err)
	}
	if stored.Status != uploadStatusCompleted {
		t.Fatalf("upload status after retry = %q, want %q", stored.Status, uploadStatusCompleted)
	}
}
