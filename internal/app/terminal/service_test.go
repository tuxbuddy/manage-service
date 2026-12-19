package terminal

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func setup(t *testing.T) (*Service, *model.User, *model.Agent) {
	t.Helper()
	return setupNamed(t, ":memory:")
}

// setupNamed 指定库名建测试环境：长轮询用例有并发读写（挂起中的拉取 goroutine
// 与主 goroutine 的会话/输入写入），内存库是共享缓存形态、同表并发会报
// SQLITE_LOCKED，须用文件库（WAL：读写可并发、写由 busy_timeout 排队）。
func setupNamed(t *testing.T, dbName string) (*Service, *model.User, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: dbName}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	if err := db.GetDB().WithContext(ctx).Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	agent := &model.Agent{AgentUUID: "uuid-t1", Hostname: "node-a", IP: "10.0.0.5",
		ProjectID: project.ID, Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return NewService(), admin, agent
}

func TestTerminalSessionLifecycle(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if view.State != model.TerminalStateActive || view.AgentID != agent.ID {
		t.Fatalf("unexpected session: %+v", view)
	}

	// 输入校验：空/超长拒绝；正常输入落库。
	if err := svc.Input(ctx, admin, view.ID, ""); err == nil {
		t.Fatal("empty input should be rejected")
	}
	if err := svc.Input(ctx, admin, view.ID, "echo hi\n"); err != nil {
		t.Fatalf("input: %v", err)
	}

	// agent 拉取：活跃会话 + 未投递输入（只投递一次）。
	work, err := svc.AgentWork(ctx, agent.ID, 50, 0)
	if err != nil {
		t.Fatalf("agent work: %v", err)
	}
	if len(work.Sessions) != 1 || work.Sessions[0] != view.ID || len(work.Inputs) != 1 || work.Inputs[0].Data != "echo hi\n" {
		t.Fatalf("unexpected work: %+v", work)
	}
	work2, err := svc.AgentWork(ctx, agent.ID, 50, 0)
	if err != nil {
		t.Fatalf("agent work 2: %v", err)
	}
	if len(work2.Inputs) != 0 {
		t.Fatalf("inputs should be delivered only once: %+v", work2.Inputs)
	}

	// 回传输出：浏览器按 after_id 增量拉取。
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{SessionID: view.ID, Data: "hi\n"}); err != nil {
		t.Fatalf("agent output: %v", err)
	}
	out, err := svc.Output(ctx, admin, view.ID, 0, 100)
	if err != nil {
		t.Fatalf("output: %v", err)
	}
	if len(out.List) != 1 || out.List[0].Data != "hi\n" || out.State != model.TerminalStateActive {
		t.Fatalf("unexpected output view: %+v", out)
	}
	cursor := out.List[0].ID
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{SessionID: view.ID, Data: "more\n"}); err != nil {
		t.Fatalf("agent output 2: %v", err)
	}
	out2, err := svc.Output(ctx, admin, view.ID, cursor, 100)
	if err != nil || len(out2.List) != 1 || out2.List[0].Data != "more\n" {
		t.Fatalf("incremental output mismatch: %+v err=%v", out2, err)
	}

	// 关闭：幂等；关闭后输入拒绝。
	if err := svc.Close(ctx, admin, view.ID); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := svc.Close(ctx, admin, view.ID); err != nil {
		t.Fatalf("close idempotent: %v", err)
	}
	if err := svc.Input(ctx, admin, view.ID, "late\n"); err == nil {
		t.Fatal("input to closed session should be rejected")
	}

	// 新会话顶替旧活跃会话。
	s2, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session 2: %v", err)
	}
	s3, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session 3: %v", err)
	}
	old, err := svc.GetSession(ctx, admin, s2.ID)
	if err != nil {
		t.Fatalf("get session 2: %v", err)
	}
	if old.State != model.TerminalStateClosed || s3.State != model.TerminalStateActive {
		t.Fatalf("old session not closed: old=%s new=%s", old.State, s3.State)
	}

	// shell 退出回传：会话自动关闭。
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{SessionID: s3.ID, Data: "", Exited: true, ExitCode: 0}); err != nil {
		t.Fatalf("agent exited report: %v", err)
	}
	after, err := svc.GetSession(ctx, admin, s3.ID)
	if err != nil || after.State != model.TerminalStateClosed {
		t.Fatalf("session should close on shell exit: %+v err=%v", after, err)
	}

	// 越权：普通用户不能访问未加入项目的会话。
	other := &model.User{ID: 777, Username: "other", Status: model.UserStatusActive}
	if _, err := svc.CreateSession(ctx, other, agent.ID); err == nil {
		t.Fatal("non-member should not create session")
	}
	if _, err := svc.GetSession(ctx, other, view.ID); err == nil {
		t.Fatal("non-member should not read session")
	}
}

// TestTerminalIdleCloseAndRetention 空闲兜底关闭与保留期清理（issue #95：
// 空闲兜底从 AgentWork 请求路径移入 RunRetention 的后台巡检——AgentWork
// 拉取本身不再产生写事务）。
func TestTerminalIdleCloseAndRetention(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// 会话 updated_at 回填到空闲窗口之外：AgentWork 拉取不关闭它（纯读），
	// 后台 sweep（RunRetention 巡检同路径）关闭它。
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", view.ID).
		Update("updated_at", time.Now().UTC().Add(-terminalIdleTimeout-time.Minute)).Error; err != nil {
		t.Fatalf("backdate session: %v", err)
	}
	work, err := svc.AgentWork(ctx, agent.ID, 50, 0)
	if err != nil {
		t.Fatalf("agent work: %v", err)
	}
	if len(work.Sessions) != 1 {
		t.Fatalf("agent work must not close idle sessions (no write path), got %+v", work.Sessions)
	}
	if closed, err := svc.repo.CloseIdleSessions(ctx,
		time.Now().UTC().Add(-terminalIdleTimeout), time.Now().UTC()); err != nil || closed != 1 {
		t.Fatalf("idle sweep: closed=%d err=%v", closed, err)
	}
	row, err := svc.GetSession(ctx, admin, view.ID)
	if err != nil || row.State != model.TerminalStateClosed {
		t.Fatalf("idle session not closed: %+v err=%v", row, err)
	}

	// 保留期：新鲜行不被清理；回填到保留期外的输出与会话被清理（活跃会话永不清理）。
	fresh := &model.TerminalOutput{SessionID: view.ID, Data: "fresh", CreatedAt: time.Now().UTC()}
	if err := db.GetDB().WithContext(ctx).Create(fresh).Error; err != nil {
		t.Fatalf("create fresh output: %v", err)
	}
	stale := &model.TerminalOutput{SessionID: view.ID, Data: "stale", CreatedAt: time.Now().UTC().AddDate(0, 0, -terminalRetentionDays-1)}
	if err := db.GetDB().WithContext(ctx).Create(stale).Error; err != nil {
		t.Fatalf("create stale output: %v", err)
	}
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", view.ID).
		Update("updated_at", time.Now().UTC().AddDate(0, 0, -terminalRetentionDays-1)).Error; err != nil {
		t.Fatalf("backdate closed session: %v", err)
	}
	removed, err := svc.repo.PurgeBefore(ctx, time.Now().UTC().AddDate(0, 0, -terminalRetentionDays))
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if removed < 2 {
		t.Fatalf("expected at least 2 purged rows (stale output + closed session), got %d", removed)
	}
	if _, err := svc.repo.GetSession(ctx, view.ID); err == nil {
		t.Fatal("stale closed session should be purged")
	}
	var remain int64
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalOutput{}).
		Where("id = ?", fresh.ID).Count(&remain).Error; err != nil || remain != 1 {
		t.Fatalf("fresh output should survive purge: remain=%d err=%v", remain, err)
	}
}

// TestTouchThrottle issue #95：同一会话的 TouchSession 在窗口内只落一次
// UPDATE（活跃会话的输出回传不再每片抢写锁）；窗口外恢复写入。
func TestTouchThrottle(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	base := time.Now().UTC().Truncate(time.Second)
	svc.now = func() time.Time { return base }

	svc.touch(ctx, view.ID, base)
	row, err := svc.repo.GetSession(ctx, view.ID)
	if err != nil || !row.UpdatedAt.Equal(base) {
		t.Fatalf("first touch must write: %+v err=%v", row, err)
	}
	// 窗口内第二次 touch：不写（updated_at 不变）。
	svc.touch(ctx, view.ID, base.Add(3*time.Second))
	row, _ = svc.repo.GetSession(ctx, view.ID)
	if !row.UpdatedAt.Equal(base) {
		t.Fatalf("throttled touch must not write: updated_at=%v", row.UpdatedAt)
	}
	// 窗口外：恢复写入。
	later := base.Add(touchThrottleWindow + time.Second)
	svc.now = func() time.Time { return later }
	svc.touch(ctx, view.ID, later)
	row, _ = svc.repo.GetSession(ctx, view.ID)
	if !row.UpdatedAt.Equal(later) {
		t.Fatalf("touch after window must write: updated_at=%v want=%v", row.UpdatedAt, later)
	}
}

// TestTouchThrottleSweep 机会式回收：超阈值时清理窗口外的旧条目，
// map 不随打开过的会话数无界增长。
func TestTouchThrottleSweep(t *testing.T) {
	var th touchThrottle
	now := time.Now()
	// 塞满过期条目（旧时间戳）。
	old := now.Add(-time.Hour)
	for i := 0; i < touchThrottleMaxEntries; i++ {
		if !th.allow(uint64(i+1), old, touchThrottleWindow) {
			t.Fatalf("entry %d must pass (stale map)", i+1)
		}
	}
	// 新会话放行并触发回收。
	if !th.allow(uint64(touchThrottleMaxEntries+1), now, touchThrottleWindow) {
		t.Fatal("new session must pass after opportunistic sweep")
	}
	th.mu.Lock()
	size := len(th.last)
	th.mu.Unlock()
	if size != 1 {
		t.Fatalf("map size after sweep = %d, want 1", size)
	}
}

// TestAgentWorkLongPollDisabled issue #95：TERMINAL_LONG_POLL_ENABLED 缺省
// 关闭——wait_ms 参数被忽略，拉空立即返回（行为与现状一致）。
func TestAgentWorkLongPollDisabled(t *testing.T) {
	svc, _, agent := setup(t)
	ctx := context.Background()

	start := time.Now()
	work, err := svc.AgentWork(ctx, agent.ID, 50, 20000)
	if err != nil {
		t.Fatalf("agent work: %v", err)
	}
	if len(work.Sessions) != 0 || len(work.Inputs) != 0 {
		t.Fatalf("expected empty work: %+v", work)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("disabled long poll must return immediately, took %v", elapsed)
	}
	// 开关关闭时即便服务开着 wait 也不生效（开关在服务层判定）。
	svc.longPollEnabled = true
	_ = svc
}

// TestAgentWorkLongPollWakes issue #95：长轮询开启时拉空挂起，新会话唤醒
// 立即返回；Input 写路径同样触发唤醒；无唤醒时到限返回空。
func TestAgentWorkLongPollWakes(t *testing.T) {
	svc, admin, agent := setupNamed(t, filepath.Join(t.TempDir(), "terminal-longpoll.db"))
	svc.longPollEnabled = true
	ctx := context.Background()

	// 1) 会话创建唤醒：拉空挂起，100ms 后创建会话 → AgentWork 提前返回且非空。
	done := make(chan *AgentWork, 1)
	errCh := make(chan error, 1)
	go func() {
		work, err := svc.AgentWork(ctx, agent.ID, 50, 10000)
		if err != nil {
			errCh <- err
			return
		}
		done <- work
	}()
	time.Sleep(100 * time.Millisecond)
	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	select {
	case work := <-done:
		if len(work.Sessions) != 1 || work.Sessions[0] != view.ID {
			t.Fatalf("woken work missing session: %+v", work)
		}
	case err := <-errCh:
		t.Fatalf("agent work: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("long poll did not return after session wake")
	}

	// 2) Input 写路径触发唤醒：直接登记等待者验证接线（有活跃会话时拉取
	// 恒非空、立即返回，长轮询不会挂起，只能这样观察 Input 的唤醒）。
	ch := svc.wakes.register(agent.ID)
	if err := svc.Input(ctx, admin, view.ID, "echo long\n"); err != nil {
		t.Fatalf("input: %v", err)
	}
	select {
	case <-ch:
	default:
		t.Fatal("input must wake the agent waiter (issue #95)")
	}

	// 3) 无唤醒：到限返回空（不悬挂）。用没有活跃会话的第二只节点——
	// 有活跃会话时拉取恒非空、立即返回（正是第一部分的行为）。
	agent2 := &model.Agent{AgentUUID: "uuid-t2", Hostname: "node-b", IP: "10.0.0.6",
		ProjectID: agent.ProjectID, Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := dao.NewAgentRepository().Create(ctx, agent2); err != nil {
		t.Fatalf("create agent2: %v", err)
	}
	start := time.Now()
	work, err := svc.AgentWork(ctx, agent2.ID, 50, 150)
	if err != nil {
		t.Fatalf("agent work timeout: %v", err)
	}
	if len(work.Sessions) != 0 || len(work.Inputs) != 0 {
		t.Fatalf("expected empty work after wait: %+v", work)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("long poll waited too long: %v", elapsed)
	}
}

// TestLongPollWaitDurationCap wait_ms 归一化：非正数 = 0，上限钳到 25s
// （issue #95 决策点 D2）。
func TestLongPollWaitDurationCap(t *testing.T) {
	cases := map[int]time.Duration{
		0:     0,
		-5:    0,
		150:   150 * time.Millisecond,
		25000: 25 * time.Second,
		60000: 25 * time.Second,
	}
	for in, want := range cases {
		if got := longPollWaitDuration(in); got != want {
			t.Fatalf("longPollWaitDuration(%dms) = %v, want %v", in, got, want)
		}
	}
}

// TestAgentWakePoolWakeAll 唤醒器：多等待者全部收到唤醒；无人等待时空操作。
func TestAgentWakePoolWakeAll(t *testing.T) {
	pool := newAgentWakePool()
	ch1 := pool.register(7)
	ch2 := pool.register(7)
	ch3 := pool.register(8)
	pool.wake(7)
	select {
	case <-ch1:
	default:
		t.Fatal("waiter 1 not woken")
	}
	select {
	case <-ch2:
	default:
		t.Fatal("waiter 2 not woken")
	}
	select {
	case <-ch3:
		t.Fatal("waiter 3 (other agent) must not be woken")
	default:
	}
	pool.deregister(7, ch1)
	pool.deregister(7, ch2)
	pool.deregister(8, ch3)
	pool.wake(7) // 无人等待：不得 panic
}
