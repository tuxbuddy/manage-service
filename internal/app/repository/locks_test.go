package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 未过期的租约必须拒绝第二持有者（同进程并发同样冲突），且对外保持旧
// tryRepoLock 的 Conflict 语义；释放后可重新获取。
func TestLockRepoConflictMapsTo409(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}

	first, err := lockRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if first.FencingToken == 0 {
		t.Fatal("database lease should carry a positive fencing token")
	}
	second, err := lockRepo(ctx, repo.ID)
	if err == nil {
		second.Release()
		t.Fatal("second acquire while held should fail")
	}
	assertBizCode(t, err, apperrors.CodeConflict)

	// 释放后可重新获取。
	first.Release()
	third, err := lockRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	defer third.Release()
}

// 旧持有者租约被接管后，提交点的 Validate 必须拒绝（fencing）。
func TestLeaseValidateRejectsStaleHolderAfterTakeover(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}

	lease, err := lockRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer lease.Release()
	if err := lease.Validate(ctx); err != nil {
		t.Fatalf("validate while held: %v", err)
	}

	// 模拟持有者进程崩溃：租约过期，另一副本接管（token 单调自增）。
	if err := db.GetDB().Model(&model.RepositoryControlLease{}).
		Where("repository_id = ?", repo.ID).
		Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	takeover, err := dao.NewRepositoryControlLeaseRepository().Acquire(ctx, repo.ID,
		"other-replica", repoLeaseTTL)
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	if takeover.FencingToken <= lease.FencingToken {
		t.Fatalf("takeover token not monotonic: %d after %d",
			takeover.FencingToken, lease.FencingToken)
	}

	if err := lease.Validate(ctx); err == nil {
		t.Fatal("stale holder validate accepted")
	} else {
		assertBizCode(t, err, apperrors.CodeConflict)
	}
	// 旧持有者的释放不能踢掉新持有者：Release 条件删除不命中即可。
	lease.Release()
	var rows []model.RepositoryControlLease
	if err := db.GetDB().Where("repository_id = ?", repo.ID).Find(&rows).Error; err != nil || len(rows) != 1 {
		t.Fatalf("stale release removed new holder's lease: rows=%d err=%v", len(rows), err)
	}
	if rows[0].Holder != "other-replica" {
		t.Fatalf("lease holder = %q, want other-replica", rows[0].Holder)
	}
}

// standalone 模式行为保持不变：进程内互斥、无 fencing token（0）、Validate 恒通过。
func TestStandaloneLockModeKeepsInProcessMutex(t *testing.T) {
	env := newTestEnv(t)
	old := conf.GlobalConfig.Repository.LockMode
	conf.GlobalConfig.Repository.LockMode = lockModeStandalone
	t.Cleanup(func() { conf.GlobalConfig.Repository.LockMode = old })

	ctx := context.Background()
	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}

	first, err := lockRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if first.FencingToken != 0 {
		t.Fatalf("standalone fencing token = %d, want 0", first.FencingToken)
	}
	if err := first.Validate(ctx); err != nil {
		t.Fatalf("standalone validate should always pass: %v", err)
	}
	second, err := lockRepo(ctx, repo.ID)
	if err == nil {
		second.Release()
		t.Fatal("standalone second acquire should fail")
	}
	assertBizCode(t, err, apperrors.CodeConflict)
	first.Release()
	third, err := lockRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("standalone re-acquire: %v", err)
	}
	third.Release()
}

// lockRepo 冲突错误保持与旧实现一致的文案，便于前端/脚本按 409 处理。
func TestLockRepoConflictMessageUnchanged(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}
	first, err := lockRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer first.Release()
	_, err = lockRepo(ctx, repo.ID)
	var biz *apperrors.AppError
	if !errors.As(err, &biz) || biz.Message != "another repository task is running" {
		t.Fatalf("conflict message = %v, want \"another repository task is running\"", err)
	}
}
