package repository

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newLeaseTestDB 初始化独立内存库并注册租约表（轻量版，不建用户/项目）。
func newLeaseTestDB(t *testing.T) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
}

// TestAcquireRepoLeaseLifecycle：获取 → 二次获取 Conflict → fencing 通过 →
// 释放后立即可重新获取（不必等过期）。
func TestAcquireRepoLeaseLifecycle(t *testing.T) {
	newLeaseTestDB(t)
	ctx := context.Background()

	l1, err := acquireRepoLease(ctx, 100)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if l1.token != 1 {
		t.Fatalf("first lease token = %d, want 1", l1.token)
	}
	if err := l1.VerifyFencing(ctx); err != nil {
		t.Fatalf("verify fresh lease: %v", err)
	}
	if _, err := acquireRepoLease(ctx, 100); err == nil {
		t.Fatal("second acquire must conflict while lease held")
	} else {
		assertBizCode(t, err, apperrors.CodeConflict)
	}

	l1.Release()
	l2, err := acquireRepoLease(ctx, 100)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	defer l2.Release()
	if err := l2.VerifyFencing(ctx); err != nil {
		t.Fatalf("verify re-acquired lease: %v", err)
	}
}

// TestRepoLeaseFencingRejectsStaleHolder：模拟旧实例长任务后恢复——
// 租约过期 → 其他实例接管（token 推进）→ 旧实例的 fencing 校验失败，
// 其 Release 也不能误删新实例的租约。
func TestRepoLeaseFencingRejectsStaleHolder(t *testing.T) {
	newLeaseTestDB(t)
	ctx := context.Background()

	l1, err := acquireRepoLease(ctx, 200)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// 强制过期（等价于 leaseTTL 内无心跳）
	if err := db.GetDB().Model(&model.RepositoryLease{}).
		Where("resource_type = ? AND resource_id = ?", model.RepositoryLeaseResourceRepo, 200).
		Update("lease_until", time.Now().UTC().Add(-time.Second)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	// 另一副本接管
	token2, ok, err := dao.NewRepositoryLeaseRepository().Acquire(ctx,
		model.RepositoryLeaseResourceRepo, 200, "other-instance", leaseTTL, time.Now().UTC())
	if err != nil || !ok || token2 != l1.token+1 {
		t.Fatalf("takeover: token=%d ok=%v err=%v", token2, ok, err)
	}

	if err := l1.VerifyFencing(ctx); err == nil {
		t.Fatal("stale holder fencing must be rejected")
	} else {
		assertBizCode(t, err, apperrors.CodeConflict)
	}
	l1.Release() // token 不匹配，应被拒绝（不删行）
	var count int64
	if err := db.GetDB().Model(&model.RepositoryLease{}).
		Where("resource_type = ? AND resource_id = ?", model.RepositoryLeaseResourceRepo, 200).
		Count(&count).Error; err != nil {
		t.Fatalf("count leases: %v", err)
	}
	if count != 1 {
		t.Fatalf("new holder lease must survive stale release, rows=%d", count)
	}
	// 新持有者校验通过
	l2 := &repoLease{resourceType: model.RepositoryLeaseResourceRepo, resourceID: 200,
		holder: "other-instance", token: token2, stop: make(chan struct{})}
	if err := l2.VerifyFencing(ctx); err != nil {
		t.Fatalf("new holder fencing must pass: %v", err)
	}
	l2.Release()
}

// TestRepoLeaseConcurrentAcquireSingleWinner：单实例内两条并发路径争同一仓库
// 租约（等价旧 KeyedMutex 的命中即拒语义）恰好一胜。
func TestRepoLeaseConcurrentAcquireSingleWinner(t *testing.T) {
	newLeaseTestDB(t)
	ctx := context.Background()

	const workers = 8
	var winners atomic.Int32
	var firstToken uint64
	var mu sync.Mutex
	var winner *repoLease
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, err := acquireRepoLease(ctx, 300)
			if err != nil {
				return
			}
			winners.Add(1)
			atomic.StoreUint64(&firstToken, lease.token)
			// 赢家持有到测试结束再释放：立刻释放会让下一个 goroutine 成为新赢家。
			mu.Lock()
			if winner == nil {
				winner = lease
			}
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	if winner != nil {
		winner.Release()
	}
	if winners.Load() != 1 {
		t.Fatalf("exactly one winner expected, got %d", winners.Load())
	}
	if firstToken == 0 {
		t.Fatal("winner token not recorded")
	}
}

// TestTriggerSyncConflictWhileLeaseHeld：端到端验证 sync 走数据库租约——
// 手持租约时 TriggerSync 直接 Conflict（此前是进程内 KeyedMutex 拒绝）。
func TestTriggerSyncConflictWhileLeaseHeld(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}

	lease, err := acquireRepoLease(ctx, repo.ID)
	if err != nil {
		t.Fatalf("hold lease: %v", err)
	}
	defer lease.Release()

	if _, err := env.repoSvc.TriggerSync(ctx, env.alice, repo.ID); err == nil {
		t.Fatal("TriggerSync must conflict while lease is held elsewhere")
	} else {
		assertBizCode(t, err, apperrors.CodeConflict)
	}

	// 释放后可正常触发（0 个启用源：不出网，直接空跑成功）
	lease.Release()
	task, err := env.repoSvc.TriggerSync(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("TriggerSync after release: %v", err)
	}
	if task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailed {
		t.Fatalf("unexpected task status: %s", task.Status)
	}
}
