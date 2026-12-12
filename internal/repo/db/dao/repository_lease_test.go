package dao

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newLeaseDBPair 建两个独立连接池指向同一内存库，模拟双副本：
// 每个用例独立 DSN，避免互相污染；cache=shared 保证两池看到同一份数据。
func newLeaseDBPair(t *testing.T) (*RepositoryLeaseRepository, *RepositoryLeaseRepository) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	open := func() *gorm.DB {
		gormDB, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		return gormDB
	}
	dbA, dbB := open(), open()
	if err := dbA.AutoMigrate(&model.RepositoryLease{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &RepositoryLeaseRepository{db: dbA}, &RepositoryLeaseRepository{db: dbB}
}

func expireLease(t *testing.T, repo *RepositoryLeaseRepository, resourceID uint64) {
	t.Helper()
	if err := repo.db.Model(&model.RepositoryLease{}).
		Where("resource_type = ? AND resource_id = ?", model.RepositoryLeaseResourceRepo, resourceID).
		Update("lease_until", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

// TestLeaseAcquireExclusive：未过期租约期间第二个副本获取失败（命中即拒），
// 释放后可重新获取；首次获取 fencing token 为 1。
func TestLeaseAcquireExclusive(t *testing.T) {
	a, b := newLeaseDBPair(t)
	ctx := context.Background()
	now := time.Now().UTC()

	tokenA, ok, err := a.Acquire(ctx, model.RepositoryLeaseResourceRepo, 7, "instance-a", time.Minute, now)
	if err != nil || !ok || tokenA != 1 {
		t.Fatalf("first acquire: token=%d ok=%v err=%v", tokenA, ok, err)
	}

	tokenB, ok, err := b.Acquire(ctx, model.RepositoryLeaseResourceRepo, 7, "instance-b", time.Minute, now.Add(time.Second))
	if err != nil {
		t.Fatalf("second acquire returned error, want clean conflict: %v", err)
	}
	if ok || tokenB != 0 {
		t.Fatalf("second acquire must lose while lease is fresh: ok=%v token=%d", ok, tokenB)
	}

	// 释放后（而非等过期）即可立即重新获取；删除重建 token 从 1 开始。
	if released, err := a.Release(ctx, model.RepositoryLeaseResourceRepo, 7, "instance-a", tokenA); err != nil || !released {
		t.Fatalf("release: released=%v err=%v", released, err)
	}
	tokenB, ok, err = b.Acquire(ctx, model.RepositoryLeaseResourceRepo, 7, "instance-b", time.Minute, now)
	if err != nil || !ok || tokenB != 1 {
		t.Fatalf("re-acquire after release: token=%d ok=%v err=%v", tokenB, ok, err)
	}
}

// TestLeaseTakeoverAfterExpiry：过期后另一副本接管，token 自增；
// 旧持有者 fencing 校验被拒、释放被拒；过期租约可被重新获取。
func TestLeaseTakeoverAfterExpiry(t *testing.T) {
	a, b := newLeaseDBPair(t)
	ctx := context.Background()
	now := time.Now().UTC()

	tokenA, ok, err := a.Acquire(ctx, model.RepositoryLeaseResourceRepo, 9, "instance-a", time.Minute, now)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	expireLease(t, a, 9)

	// 过期租约可被接管，token 单调递增
	tokenB, ok, err := b.Acquire(ctx, model.RepositoryLeaseResourceRepo, 9, "instance-b", time.Minute, time.Now().UTC())
	if err != nil || !ok || tokenB != tokenA+1 {
		t.Fatalf("takeover: token=%d want %d ok=%v err=%v", tokenB, tokenA+1, ok, err)
	}

	// 旧持有者的 fencing 校验与释放都被拒绝
	if valid, err := a.VerifyFencing(ctx, model.RepositoryLeaseResourceRepo, 9, "instance-a", tokenA, time.Now().UTC()); err != nil || valid {
		t.Fatalf("stale holder fencing must fail: valid=%v err=%v", valid, err)
	}
	if released, err := a.Release(ctx, model.RepositoryLeaseResourceRepo, 9, "instance-a", tokenA); err != nil || released {
		t.Fatalf("stale holder release must be refused: released=%v err=%v", released, err)
	}
	// 新持有者持有者校验通过，且租约行未被旧持有者的释放请求误删
	if valid, err := b.VerifyFencing(ctx, model.RepositoryLeaseResourceRepo, 9, "instance-b", tokenB, time.Now().UTC()); err != nil || !valid {
		t.Fatalf("new holder fencing must pass: valid=%v err=%v", valid, err)
	}
}

// TestLeaseRenewKeepsToken：续约延长租期且 token 不变；token/holder 不匹配
// 的续约失败；续约期间其他副本无法获取。
func TestLeaseRenewKeepsToken(t *testing.T) {
	a, b := newLeaseDBPair(t)
	ctx := context.Background()
	now := time.Now().UTC()

	token, ok, err := a.Acquire(ctx, model.RepositoryLeaseResourceRepo, 11, "instance-a", 10*time.Second, now)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}

	// 续约成功：lease_until 后移，token 不变
	if renewed, err := a.Renew(ctx, model.RepositoryLeaseResourceRepo, 11, "instance-a", token, time.Minute,
		now.Add(5*time.Second)); err != nil || !renewed {
		t.Fatalf("renew: renewed=%v err=%v", renewed, err)
	}
	var row model.RepositoryLease
	if err := a.db.Where("resource_type = ? AND resource_id = ?", model.RepositoryLeaseResourceRepo, 11).
		First(&row).Error; err != nil {
		t.Fatalf("load lease: %v", err)
	}
	if !row.LeaseUntil.After(now.Add(50*time.Second)) || row.FencingToken != token {
		t.Fatalf("renew did not extend/token changed: %+v", row)
	}

	// 续约期间其他副本获取失败
	if _, ok, err := b.Acquire(ctx, model.RepositoryLeaseResourceRepo, 11, "instance-b", time.Minute, now.Add(6*time.Second)); err != nil || ok {
		t.Fatalf("acquire during fresh lease must fail: ok=%v err=%v", ok, err)
	}

	// holder 或 token 不匹配的续约失败
	if renewed, err := a.Renew(ctx, model.RepositoryLeaseResourceRepo, 11, "instance-a", token+5, time.Minute, now.Add(7*time.Second)); err != nil || renewed {
		t.Fatalf("renew with wrong token must fail: renewed=%v err=%v", renewed, err)
	}
	if renewed, err := a.Renew(ctx, model.RepositoryLeaseResourceRepo, 11, "instance-b", token, time.Minute, now.Add(7*time.Second)); err != nil || renewed {
		t.Fatalf("renew with wrong holder must fail: renewed=%v err=%v", renewed, err)
	}
}

// TestLeaseConcurrentAcquireSingleWinner：两副本多 goroutine 并发获取同一资源，
// 恰好一个赢家（事务 + 唯一约束保证）。
func TestLeaseConcurrentAcquireSingleWinner(t *testing.T) {
	a, b := newLeaseDBPair(t)
	ctx := context.Background()

	const workers = 12
	var winners atomic.Int32
	var mu sync.Mutex
	var winnerTokens []uint64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			repo := a
			if n%2 == 1 {
				repo = b
			}
			holder := fmt.Sprintf("instance-%d", n)
			<-start
			token, ok, err := repo.Acquire(ctx, model.RepositoryLeaseResourceRepo, 42, holder, time.Minute, time.Now().UTC())
			if err != nil {
				t.Errorf("acquire error: %v", err)
				return
			}
			if ok {
				winners.Add(1)
				mu.Lock()
				winnerTokens = append(winnerTokens, token)
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 {
		t.Fatalf("exactly one winner expected, got %d", winners.Load())
	}
	if len(winnerTokens) != 1 || winnerTokens[0] != 1 {
		t.Fatalf("first winner must get fencing token 1, got %v", winnerTokens)
	}
	if _, _, err := a.Acquire(ctx, model.RepositoryLeaseResourceRepo, 42, "after", time.Minute, time.Now().UTC()); err != nil {
		t.Fatalf("post-race acquire must be a clean conflict, got %v", err)
	}
}

// TestLeaseVerifyMissingRow：租约行不存在（已释放）时 fencing 校验失败而不是报错。
func TestLeaseVerifyMissingRow(t *testing.T) {
	a, _ := newLeaseDBPair(t)
	ctx := context.Background()
	valid, err := a.VerifyFencing(ctx, model.RepositoryLeaseResourceRepo, 77, "instance-a", 1, time.Now().UTC())
	if err != nil {
		t.Fatalf("verify on missing row must not error: %v", err)
	}
	if valid {
		t.Fatal("missing row must fail fencing check")
	}
}
