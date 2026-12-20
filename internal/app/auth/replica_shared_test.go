package auth

import (
	"context"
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
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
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
