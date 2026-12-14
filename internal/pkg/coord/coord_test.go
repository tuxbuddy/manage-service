package coord

import (
	"context"
	"fmt"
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

// newCoordTestEnv 文件库（WAL）+ 打开 coordination 开关：
// 并发接管要真实并发写，共享缓存内存库会撞 SQLITE_LOCKED。
func newCoordTestEnv(t *testing.T) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite",
		DBName: filepath.Join(t.TempDir(), "coord.db")}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Coordination: conf.CoordinationConfig{Enabled: true},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
}

// fakeClock 可推进的假时钟（多副本过期/接管判定的测试驱动）。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Now().UTC()}
}
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// 判据：同一 name 只有一个副本是 leader（两个 goroutine 并发 ShouldRun，
// 恰好一个拿到执行权）。
func TestGateConcurrentOnlyOneLeads(t *testing.T) {
	newCoordTestEnv(t)
	const rounds = 20
	for i := 0; i < rounds; i++ {
		name := fmt.Sprintf("gate-race-%d", i)
		gA := New(name, time.Minute, WithHolder("replica-a"))
		gB := New(name, time.Minute, WithHolder("replica-b"))

		var start sync.WaitGroup
		start.Add(1)
		var leads atomic.Int32
		var wg sync.WaitGroup
		for _, g := range []*Gate{gA, gB} {
			wg.Add(1)
			go func(g *Gate) {
				defer wg.Done()
				start.Wait()
				ok, err := g.ShouldRun(context.Background())
				if err != nil {
					t.Errorf("ShouldRun: %v", err)
					return
				}
				if ok {
					leads.Add(1)
				}
			}(g)
		}
		start.Done()
		wg.Wait()
		if got := leads.Load(); got != 1 {
			t.Fatalf("round %d: leaders = %d, want exactly 1", i, got)
		}
	}
}

// 判据：release 后另一副本接管（优雅下线让位）。
func TestGateFailoverOnRelease(t *testing.T) {
	newCoordTestEnv(t)
	ctx := context.Background()
	gA := New("gate-release", time.Minute, WithHolder("replica-a"))
	gB := New("gate-release", time.Minute, WithHolder("replica-b"))

	ok, err := gA.ShouldRun(ctx)
	if err != nil || !ok {
		t.Fatalf("A acquire = %v, %v; want true", ok, err)
	}
	if ok, _ := gB.ShouldRun(ctx); ok {
		t.Fatal("B must not lead while A holds")
	}
	if err := gA.Release(ctx); err != nil {
		t.Fatalf("A release: %v", err)
	}
	ok, err = gB.ShouldRun(ctx)
	if err != nil || !ok {
		t.Fatalf("B acquire after release = %v, %v; want true", ok, err)
	}
}

// 判据：leader 崩溃（租约过期）后另一副本接管，旧 leader 续约失败让位。
func TestGateFailoverOnExpiry(t *testing.T) {
	newCoordTestEnv(t)
	ctx := context.Background()
	clock := newFakeClock()
	ttl := time.Minute
	gA := New("gate-expiry", ttl, WithHolder("replica-a"), WithClock(clock.Now))
	gB := New("gate-expiry", ttl, WithHolder("replica-b"), WithClock(clock.Now))

	if ok, err := gA.ShouldRun(ctx); err != nil || !ok {
		t.Fatalf("A acquire = %v, %v; want true", ok, err)
	}
	// A 崩溃：不续约，推进假时钟越过租约。
	clock.Advance(2 * ttl)
	ok, err := gB.ShouldRun(ctx)
	if err != nil || !ok {
		t.Fatalf("B acquire after expiry = %v, %v; want true", ok, err)
	}
	// 旧 leader（A）复活：续约失败（token 已易主）→ 丢领导权。
	if ok, err := gA.ShouldRun(ctx); err != nil {
		t.Fatalf("A re-check: %v", err)
	} else if ok {
		t.Fatal("stale leader must lose leadership after takeover")
	}
}

// 判据：coordination.enabled=false 时恒放行（单副本回退语义）。
func TestGateDisabledAlwaysRuns(t *testing.T) {
	newCoordTestEnv(t)
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Coordination: conf.CoordinationConfig{Enabled: false}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	gA := New("gate-off", time.Minute, WithHolder("replica-a"))
	gB := New("gate-off", time.Minute, WithHolder("replica-b"))
	if ok, err := gA.ShouldRun(context.Background()); err != nil || !ok {
		t.Fatalf("A = %v, %v; want true when disabled", ok, err)
	}
	if ok, err := gB.ShouldRun(context.Background()); err != nil || !ok {
		t.Fatalf("B = %v, %v; want true when disabled (both replicas run)", ok, err)
	}
}

// 「一个真实 ticker 装配假时钟」：Supervise 用真实 time.Ticker 驱动续约与
// run 内部的周期循环，领导门用假时钟判定过期——他者持有时 run 不启动，
// 租约过期接管后启动，失权后 run 被取消退出。
func TestSuperviseRealTickerWithFakeClock(t *testing.T) {
	newCoordTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clock := newFakeClock()
	repo := dao.NewLeaderLeaseRepository()
	// 另一副本持有未过期租约（假时钟口径：1 小时后过期）。
	if _, acquired, err := repo.Acquire(ctx, "gate-supervise", "replica-other",
		time.Hour, clock.Now()); err != nil || !acquired {
		t.Fatalf("seed other leader: acquired=%v err=%v", acquired, err)
	}

	// ttl=300ms ⇒ 续约周期 100ms（真实 ticker），retry=10ms 退避轮询。
	g := New("gate-supervise", 300*time.Millisecond,
		WithHolder("replica-self"), WithClock(clock.Now))
	var ticks atomic.Int64
	stopped := make(chan struct{})
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		Supervise(ctx, g, 10*time.Millisecond, func(runCtx context.Context) {
			// run 内部的真实周期 ticker。
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					close(stopped)
					return
				case <-ticker.C:
					ticks.Add(1)
				}
			}
		})
	}()

	// 他者持有期间：run 不得启动。
	time.Sleep(60 * time.Millisecond)
	if n := ticks.Load(); n != 0 {
		t.Fatalf("non-leader executed %d ticks, want 0", n)
	}

	// 推进假时钟越过他者租约 → 本副本接管并启动 run。
	clock.Advance(2 * time.Hour)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ticks.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if ticks.Load() == 0 {
		t.Fatal("gated run never started after takeover")
	}

	// 模拟被接管（他者抢走租约）：续约失败 ⇒ run 被取消退出。
	if _, err := repo.Release(context.Background(), "gate-supervise", "replica-other", 0); err != nil {
		t.Logf("release other (may already be gone): %v", err)
	}
	// 直接把租约改写成他者持有（token+1），本副本续约必然失败。
	if err := db.GetDB().Model(&model.LeaderLease{}).
		Where("name = ?", "gate-supervise").
		Updates(map[string]any{"holder": "replica-hijack", "fencing_token": 99,
			"expires_at": clock.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatalf("hijack lease: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("gated run must stop after leadership loss")
	}

	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Supervise did not exit on ctx cancel")
	}
	// 退出时释放租约（defer）；被劫持的残留行过期后他者可接管。
	clock.Advance(2 * time.Hour)
	if _, acquired, err := repo.Acquire(context.Background(), "gate-supervise", "replica-next",
		time.Minute, clock.Now()); err != nil || !acquired {
		t.Fatalf("takeover after shutdown: acquired=%v err=%v", acquired, err)
	}
}

// 抖动口径：Jitter(d) ∈ [d*(1-0.15), d*(1+0.15)]（全仓唯一 ±15% 来源）。
func TestJitterBounds(t *testing.T) {
	const d = time.Second
	for i := 0; i < 200; i++ {
		got := Jitter(d)
		if got < time.Duration(float64(d)*0.85) || got > time.Duration(float64(d)*1.15) {
			t.Fatalf("Jitter(%s) = %s, want within ±15%%", d, got)
		}
	}
	if Jitter(0) != 0 {
		t.Fatal("Jitter(0) must be 0")
	}
}

// 判据 3（双副本并发）：两个副本同时跑一轮审计保留期清理，
// 终态与单副本跑一轮一致（过期行全清、未过期行保留、无错误）。
func TestConcurrentSweepMatchesSingleRun(t *testing.T) {
	newCoordTestEnv(t)
	ctx := context.Background()
	repo := dao.NewAuditRepository()
	cutoff := time.Now().UTC().Add(-time.Hour)
	seed := func() {
		if err := db.GetDB().Exec("DELETE FROM audit_logs").Error; err != nil {
			t.Fatalf("clear: %v", err)
		}
		for i := 0; i < 6; i++ {
			row := &model.AuditLog{Username: "u", Action: model.AuditActionWrite,
				Path: "/sweep", CreatedAt: cutoff.Add(-time.Minute)}
			if i%2 == 0 {
				row.CreatedAt = time.Now().UTC() // 未过期
			}
			if err := db.GetDB().Create(row).Error; err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
	}
	countRows := func() int64 {
		var n int64
		if err := db.GetDB().Model(&model.AuditLog{}).Count(&n).Error; err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	// 单副本基线：清掉 3 条过期行，剩 3 条。
	seed()
	if purged, err := repo.DeleteBefore(ctx, cutoff); err != nil || purged != 3 {
		t.Fatalf("single run purged=%d err=%v, want 3", purged, err)
	}
	if got := countRows(); got != 3 {
		t.Fatalf("single run remaining=%d, want 3", got)
	}

	// 双副本并发跑同一轮清理：终态必须与单副本一致。
	seed()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	purged := make([]int64, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			purged[i], errs[i] = repo.DeleteBefore(ctx, cutoff)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("replica %d sweep error: %v", i, err)
		}
	}
	if got := countRows(); got != 3 {
		t.Fatalf("dual-replica remaining=%d, want 3 (终态与单副本一致)", got)
	}
	if total := purged[0] + purged[1]; total != 3 {
		t.Fatalf("dual-replica total purged=%d, want 3 (不重复删除)", total)
	}
}

// 判据 3（收割侧）：双副本并发跑同一轮命令超时收割，终态与单副本一致
// （过期 pending 全部转 timeout、未过期行不动、无重复副作用）。
func TestConcurrentReapMatchesSingleRun(t *testing.T) {
	newCoordTestEnv(t)
	ctx := context.Background()
	actions := dao.NewActionRepository()
	now := time.Now().UTC()
	pendingTTL := time.Minute
	grace := 0 * time.Second

	seed := func() {
		if err := db.GetDB().Exec("DELETE FROM command_actions").Error; err != nil {
			t.Fatalf("clear: %v", err)
		}
		for i := 0; i < 6; i++ {
			row := &model.CommandAction{
				BatchID: "b", ProjectID: 1, CommandID: 1, CommandTitle: "t",
				AgentID: 1, Status: model.CommandActionPending,
				CreatedAt: now.Add(-2 * time.Minute), // 过期
			}
			if i%2 == 0 {
				row.CreatedAt = now // 未过期
			}
			if err := db.GetDB().Create(row).Error; err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
	}
	countByStatus := func(status string) int64 {
		var n int64
		if err := db.GetDB().Model(&model.CommandAction{}).
			Where("status = ?", status).Count(&n).Error; err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	// 单副本基线。
	seed()
	if _, err := actions.ReapExpired(ctx, now, pendingTTL, grace); err != nil {
		t.Fatalf("single reap: %v", err)
	}
	if got := countByStatus(model.CommandActionTimeout); got != 3 {
		t.Fatalf("single run timeout=%d, want 3", got)
	}
	if got := countByStatus(model.CommandActionPending); got != 3 {
		t.Fatalf("single run pending=%d, want 3 (未过期不动)", got)
	}

	// 双副本并发收割：终态必须与单副本一致。
	seed()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = actions.ReapExpired(ctx, now, pendingTTL, grace)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("replica %d reap error: %v", i, err)
		}
	}
	if got := countByStatus(model.CommandActionTimeout); got != 3 {
		t.Fatalf("dual-replica timeout=%d, want 3 (终态与单副本一致)", got)
	}
	if got := countByStatus(model.CommandActionPending); got != 3 {
		t.Fatalf("dual-replica pending=%d, want 3", got)
	}
}
