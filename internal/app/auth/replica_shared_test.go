package auth

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// replicaTestEnv 起共享 sqlite 内存库，返回两个「副本」节流器与两个服务
// （同一 DB = 同一份节流记账与缓存代际，模拟多副本）。
func replicaTestEnv(t *testing.T) (a, b *loginThrottle, svcA, svcB *Service, users *dao.UserRepository) {
	t.Helper()
	return initReplicaEnv(t, ":memory:")
}

// replicaFileTestEnv 用 WAL 文件库验证真实并发：内存共享缓存的 SQLITE_LOCKED
// 不受 busy_timeout 节制，只适合顺序用例；生产单机走 WAL 文件库。
func replicaFileTestEnv(t *testing.T) (a, b *loginThrottle, svcA, svcB *Service, users *dao.UserRepository) {
	t.Helper()
	return initReplicaEnv(t, filepath.Join(t.TempDir(), "replica.db"))
}

func initReplicaEnv(t *testing.T, dbName string) (a, b *loginThrottle, svcA, svcB *Service, users *dao.UserRepository) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: dbName}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{JWTSecret: "unit-test-secret", TokenTTLHours: 1, AdminInitialPassword: "admin-pass"}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	store := throttleDB{repo: dao.NewAuthThrottleRepository()}
	a = newLoginThrottle(3, time.Minute, time.Minute)
	b = newLoginThrottle(3, time.Minute, time.Minute)
	a.store, b.store = store, store
	return a, b, NewService(), NewService(), dao.NewUserRepository()
}

// 跨副本节流（issue #111 核心）：副本 A 记满失败进入锁定，副本 B 必须看到
// 同一份锁定（单副本计数时代 B 可绕过阈值）；A 成功清零后 B 也解除。
func TestLockoutSharedAcrossReplicas(t *testing.T) {
	a, b, _, _, _ := replicaTestEnv(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		out := a.recordFailure("bob")
		_ = out
	}
	// 副本 B 观察到同一锁定回合（共享记账）。
	out := b.recordFailure("bob")
	if !out.locked {
		t.Fatalf("replica B must see the shared lock, outcome=%+v", out)
	}
	if remain, gated := b.gate("bob"); !gated || remain <= 0 {
		t.Fatalf("replica B gate = (%v,%v), want gated", remain, gated)
	}

	// 成功清零（副本 A），副本 B 状态同步解除。
	if res := a.reset("bob"); !res.locked {
		t.Fatal("reset should report previously locked")
	}
	if _, gated := b.gate("bob"); gated {
		t.Fatal("replica B gate must be cleared after reset")
	}
	if out := b.recordFailure("bob"); out.locked {
		t.Fatal("counter must be zeroed across replicas after reset")
	}
	_ = ctx
}

// 跨副本用户缓存代际（issue #111）：副本 A 缓存了用户，另一副本改状态并
// bump 代际后，A 最迟下一次代际轮询（测试置 0 = 直读）即回源看到新状态。
func TestAuthCacheGenerationCrossReplica(t *testing.T) {
	a, _, svcA, svcB, users := replicaTestEnv(t)
	_ = a
	ctx := context.Background()

	svcA.authGenTTL = -1 // 直读代际（禁用 5s 轮询缓存）
	svcB.authGenTTL = -1

	if err := users.Create(ctx, &model.User{Username: "carol", PasswordHash: "x",
		DisplayName: "Carol", Status: model.UserStatusActive}); err != nil {
		t.Fatalf("create carol: %v", err)
	}
	carol, err := users.GetByUsername(ctx, "carol")
	if err != nil {
		t.Fatalf("load carol: %v", err)
	}

	// 副本 A 缓存（条目带当前代际）。
	seen, err := svcA.loadAuthUserCached(ctx, carol.ID)
	if err != nil || seen.Status != model.UserStatusActive {
		t.Fatalf("first load = %+v (err %v)", seen, err)
	}

	// 另一副本禁用用户并 bump 代际（模拟跨副本失效）。
	if err := users.Update(ctx, carol.ID, map[string]any{"status": model.UserStatusDisabled}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := dao.NewAuthThrottleRepository().BumpGeneration(ctx); err != nil {
		t.Fatalf("bump: %v", err)
	}

	// 副本 A 下一次认证读取：代际比对命中 → 回源看到 disabled。
	seen, err = svcA.loadAuthUserCached(ctx, carol.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if seen.Status != model.UserStatusDisabled {
		t.Fatalf("status = %v, want disabled (cross-replica invalidation failed)", seen.Status)
	}

	// 副本 B 自身调用 InvalidateAuthCache（禁用方接口）不破坏代际。
	svcB.InvalidateAuthCache(carol.ID)
	seen, err = svcA.loadAuthUserCached(ctx, carol.ID)
	if err != nil || seen == nil {
		t.Fatalf("after invalidate = %+v (err %v)", seen, err)
	}
	if seen.Status != model.UserStatusDisabled {
		t.Fatalf("status after invalidate = %v", seen.Status)
	}
}

// checkedThrottleStore 仍使用真实的数据库和超时预算。单独报告存储失败，
// 以免把未提交的更新误诊为已提交事务之间丢失计数。
type checkedThrottleStore struct {
	throttleStore
	t *testing.T
}

func (s checkedThrottleStore) Update(ctx context.Context, key string, fn func(*authThrottleState) error) error {
	err := s.throttleStore.Update(ctx, key, fn)
	if err != nil {
		s.t.Errorf("concurrent throttle update did not commit: %v", err)
	}
	return err
}

// TestLockoutConcurrentFailuresAtomicAcrossReplicas 回归：多副本并发记失败
// 不能丢失计数（旧实现事务外 Get + Save，并发读改写会互相覆盖，导致
// 阈值内就放行或同一回合重复触发）。24 次并发失败最终应完整落账、且
// 只触发一次新锁定回合并进入锁定。
func TestLockoutConcurrentFailuresAtomicAcrossReplicas(t *testing.T) {
	a, _, _, _, _ := replicaFileTestEnv(t)
	store := checkedThrottleStore{throttleStore: a.store, t: t}
	now := a.clock()
	a.now = func() time.Time { return now }
	a.store = store
	replicas := []*loginThrottle{a}
	for i := 0; i < 3; i++ {
		th := newLoginThrottle(3, time.Minute, time.Minute)
		th.store = store
		th.now = a.now
		replicas = append(replicas, th)
	}
	const total = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	var triggered atomic.Int32
	for i := 0; i < total; i++ {
		th := replicas[i%len(replicas)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if out := th.recordFailure("bob"); out.triggered {
				triggered.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	row, err := dao.NewAuthThrottleRepository().Get(context.Background(), "bob")
	if err != nil {
		t.Fatalf("get throttle row: %v", err)
	}
	if row == nil {
		t.Fatal("throttle row missing after concurrent failures")
	}
	if row.FailCount != total {
		t.Fatalf("fail_count = %d, want %d (lost update under concurrency)", row.FailCount, total)
	}
	if row.LockedUntil.IsZero() || !row.LockedUntil.After(time.Now()) {
		t.Fatalf("locked_until = %v, want active lock", row.LockedUntil)
	}
	if got := triggered.Load(); got != 1 {
		t.Fatalf("triggered lock rounds = %d, want 1", got)
	}
}

// TestAuthCacheGenerationBumpAtomic 回归：并发的跨副本缓存代际自增必须
// 逐次累加（旧实现读当前值再写回，会丢 bump，其它副本可能感知不到失效）。
func TestAuthCacheGenerationBumpAtomic(t *testing.T) {
	replicaFileTestEnv(t)
	repo := dao.NewAuthThrottleRepository()
	ctx := context.Background()
	base, err := repo.CurrentGeneration(ctx)
	if err != nil {
		t.Fatalf("current generation: %v", err)
	}
	const bumps = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, bumps)
	for i := 0; i < bumps; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := repo.BumpGeneration(ctx); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("bump generation: %v", err)
	}
	final, err := repo.CurrentGeneration(ctx)
	if err != nil {
		t.Fatalf("final generation: %v", err)
	}
	if final != base+bumps {
		t.Fatalf("generation = %d, want %d (lost bump under concurrency)", final, base+bumps)
	}
}
