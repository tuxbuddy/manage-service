package dao

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newLeasePair 建两个独立连接指向同一个 SQLite 文件，模拟双副本：
// 各自持有独立 gorm 连接池，共享同一份数据。
func newLeasePair(t *testing.T) (replicaA, replicaB *RepositoryControlLeaseRepository) {
	t.Helper()
	dsn := "file:" + t.TempDir() + "/lease.db"
	open := func() *RepositoryControlLeaseRepository {
		gormDB, err := gorm.Open(sqlite.Open(dsn+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		if err := gormDB.AutoMigrate(&model.RepositoryControlLease{}); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		return &RepositoryControlLeaseRepository{db: gormDB}
	}
	return open(), open()
}

// 未过期的租约必须拒绝第二副本（同 holder 字符串也一样，不做重入）：
// 拿锁冲突返回 ErrLeaseHeld；token 不匹配时释放也被拒绝
// （fencing：不能释放/接管别人的租约）。接管后 token 单调自增。
func TestLeaseAcquireConflictAndRejectForeignRelease(t *testing.T) {
	a, b := newLeasePair(t)
	ctx := context.Background()

	rowA, err := a.Acquire(ctx, 1, "replica-a", time.Minute)
	if err != nil {
		t.Fatalf("replica a acquire: %v", err)
	}
	if rowA.FencingToken != 1 {
		t.Fatalf("first fencing token = %d, want 1", rowA.FencingToken)
	}
	if _, err := b.Acquire(ctx, 1, "replica-b", time.Minute); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("replica b acquire err = %v, want ErrLeaseHeld", err)
	}
	// 同 holder 字符串重入也不放行：互斥不区分持有者身份。
	if _, err := a.Acquire(ctx, 1, "replica-a", time.Minute); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("same-holder reentry err = %v, want ErrLeaseHeld", err)
	}
	// b 用自己的 token 释放：必须被拒绝。
	ok, err := b.Release(ctx, 1, "replica-b", rowA.FencingToken)
	if err != nil {
		t.Fatalf("release foreign lease: %v", err)
	}
	if ok {
		t.Fatal("foreign release accepted")
	}
	// a 正常释放后 b 才能拿到（行已删除、token 从头计数）。
	if ok, err := a.Release(ctx, 1, "replica-a", rowA.FencingToken); err != nil || !ok {
		t.Fatalf("owner release ok=%v err=%v", ok, err)
	}
	rowB, err := b.Acquire(ctx, 1, "replica-b", time.Minute)
	if err != nil {
		t.Fatalf("replica b re-acquire: %v", err)
	}
	// 行存续期间 token 严格单调：过期接管自增，不复用旧值。
	expireLease(t, b, 1)
	rowB2, err := b.Acquire(ctx, 1, "replica-b", time.Minute)
	if err != nil {
		t.Fatalf("replica b takeover: %v", err)
	}
	if rowB2.FencingToken <= rowB.FencingToken {
		t.Fatalf("takeover token not monotonic: %d after %d", rowB2.FencingToken, rowB.FencingToken)
	}
}

// 旧持有者续约与释放都必须带 token 校验：被接管后旧持有者的心跳/释放失败。
func TestLeaseExpiryTakeoverFencingStaleHolder(t *testing.T) {
	a, b := newLeasePair(t)
	ctx := context.Background()

	rowA, err := a.Acquire(ctx, 7, "replica-a", time.Minute)
	if err != nil {
		t.Fatalf("replica a acquire: %v", err)
	}
	// 模拟 replica-a 被 kill -9：租约过期（reaper 或 CAS 接管前提）。
	expireLease(t, b, 7)

	rowB, err := b.Acquire(ctx, 7, "replica-b", time.Minute)
	if err != nil {
		t.Fatalf("replica b takeover: %v", err)
	}
	if rowB.FencingToken <= rowA.FencingToken {
		t.Fatalf("takeover token not monotonic: %d after %d", rowB.FencingToken, rowA.FencingToken)
	}
	// 旧持有者恢复：心跳必须失败（token 过期，写入被拒绝的前提）。
	ok, err := a.Heartbeat(ctx, 7, "replica-a", rowA.FencingToken, time.Minute)
	if err != nil {
		t.Fatalf("stale heartbeat: %v", err)
	}
	if ok {
		t.Fatal("stale holder heartbeat accepted")
	}
	// 旧持有者的释放同样被拒绝，不能踢掉新持有者。
	ok, err = a.Release(ctx, 7, "replica-a", rowA.FencingToken)
	if err != nil {
		t.Fatalf("stale release: %v", err)
	}
	if ok {
		t.Fatal("stale holder release accepted")
	}
	// 新持有者不受影响。
	if ok, err := b.Heartbeat(ctx, 7, "replica-b", rowB.FencingToken, time.Minute); err != nil || !ok {
		t.Fatalf("new holder heartbeat ok=%v err=%v", ok, err)
	}
}

// 心跳续约必须顺带延长 expires_at。
func TestLeaseHeartbeatExtends(t *testing.T) {
	a, _ := newLeasePair(t)
	ctx := context.Background()

	row, err := a.Acquire(ctx, 3, "replica-a", time.Minute)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// 人为把租约窗口缩到快过期，心跳后应重新拉长。
	if err := a.db.Model(&model.RepositoryControlLease{}).
		Where("repository_id = ?", 3).
		Update("expires_at", time.Now().UTC().Add(1*time.Second)).Error; err != nil {
		t.Fatalf("backdate: %v", err)
	}
	if ok, err := a.Heartbeat(ctx, 3, "replica-a", row.FencingToken, time.Minute); err != nil || !ok {
		t.Fatalf("heartbeat ok=%v err=%v", ok, err)
	}
	var refreshed model.RepositoryControlLease
	if err := a.db.Where("repository_id = ?", 3).First(&refreshed).Error; err != nil {
		t.Fatalf("load lease: %v", err)
	}
	if time.Until(refreshed.ExpiresAt) < 30*time.Second {
		t.Fatalf("heartbeat did not extend lease: until %v", refreshed.ExpiresAt)
	}
}

// DeleteExpired 只清理过期租约；未过期的不动。
func TestLeaseReaperDeletesOnlyExpired(t *testing.T) {
	a, _ := newLeasePair(t)
	ctx := context.Background()

	fresh, err := a.Acquire(ctx, 11, "replica-a", time.Minute)
	if err != nil {
		t.Fatalf("acquire fresh: %v", err)
	}
	expireLease(t, a, 11)
	if _, err := a.Acquire(ctx, 12, "replica-a", time.Minute); err != nil {
		t.Fatalf("acquire alive: %v", err)
	}
	count, err := a.DeleteExpired(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if count != 1 {
		t.Fatalf("deleted %d rows, want 1", count)
	}
	var remaining []model.RepositoryControlLease
	if err := a.db.Where("repository_id = ?", 12).Find(&remaining).Error; err != nil || len(remaining) != 1 {
		t.Fatalf("alive lease removed: rows=%d err=%v", len(remaining), err)
	}
	_ = fresh
}

// 并发回归（issue #1）：两个独立连接模拟双副本抢同一仓库。首轮无行 → 恰好一个
// 插入成功；后续轮把租约拨回过期模拟持有者崩溃 → 恰好一个接管成功，且 fencing
// token 逐轮严格单调（行存续期间不复用旧值）。
func TestLeaseConcurrentAcquireSingleWinner(t *testing.T) {
	a, b := newLeasePair(t)
	ctx := context.Background()
	repos := map[string]*RepositoryControlLeaseRepository{"replica-0": a, "replica-1": b}

	const repoID = uint64(100)
	const rounds = 8
	prevToken := uint64(0)
	prevWinner := ""
	var wg sync.WaitGroup
	for round := 0; round < rounds; round++ {
		if round > 0 {
			// 上一轮赢家模拟 kill -9：租约过期后下一轮并发接管。
			expireLease(t, repos[prevWinner], repoID)
		}
		type attempt struct {
			holder string
			row    *model.RepositoryControlLease
			err    error
		}
		results := make([]attempt, 2)
		for idx, holder := range []string{"replica-0", "replica-1"} {
			wg.Add(1)
			go func(idx int, holder string) {
				defer wg.Done()
				row, err := repos[holder].Acquire(ctx, repoID, holder, time.Minute)
				results[idx] = attempt{holder: holder, row: row, err: err}
			}(idx, holder)
		}
		wg.Wait()
		var winner *attempt
		winners := 0
		for i := range results {
			if results[i].err == nil {
				winners++
				winner = &results[i]
			}
		}
		if winners != 1 {
			t.Fatalf("round %d: %d winners, want exactly 1", round, winners)
		}
		if winner.row.FencingToken <= prevToken {
			t.Fatalf("round %d: fencing token %d not greater than previous %d",
				round, winner.row.FencingToken, prevToken)
		}
		prevToken = winner.row.FencingToken
		prevWinner = winner.holder
	}
}

// expireLease 把指定仓库的租约窗口拨回过去（模拟持有者崩溃后到期）。
func expireLease(t *testing.T, repo *RepositoryControlLeaseRepository, repositoryID uint64) {
	t.Helper()
	err := repo.db.Model(&model.RepositoryControlLease{}).
		Where("repository_id = ?", repositoryID).
		Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error
	if err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}
