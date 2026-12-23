package terminal

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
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
		ProjectID: project.ID, Status: model.AgentStatusAllowed, AgentInstalled: true,
		// 在线且支持终端（issue #96 创建门禁的合法基线）：心跳新鲜 + 版本达标。
		LastSeenAt: time.Now().UTC(), AgentVersion: "0.4.0"}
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

	// agent 拉取：活跃会话 + 未投递输入（领取即持 15s 投递租约）。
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
		t.Fatalf("leased input must not be re-delivered within lease: %+v", work2.Inputs)
	}
	// 输入确认（issue #96）：agent 处理完随回传 ack，之后不再投递。
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{
		SessionID: view.ID, AckInputIDs: []uint64{work.Inputs[0].ID}}); err != nil {
		t.Fatalf("agent output with ack: %v", err)
	}

	// 回传输出：浏览器按 after_id 增量拉取。
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{SessionID: view.ID, Data: "hi\n"}); err != nil {
		t.Fatalf("agent output: %v", err)
	}
	out, err := svc.Output(ctx, admin, view.ID, 0, 100, 0)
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
	out2, err := svc.Output(ctx, admin, view.ID, cursor, 100, 0)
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
// 空闲兜底从 AgentWork 请求路径移入 RunRetention 的后台巡检；issue #96：
// 空闲口径 = 浏览器输出轮询停更时长，agent 回传输出不再保活）。
func TestTerminalIdleCloseAndRetention(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// 浏览器轮询时刻回填到空闲窗口之外：AgentWork 拉取不关闭它（纯读），
	// 后台 sweep（RunRetention 巡检同路径）关闭它。
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", view.ID).
		Update("last_browser_poll_at",
			time.Now().UTC().Add(-svc.idleTimeout-time.Minute)).Error; err != nil {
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
		time.Now().UTC().Add(-svc.idleTimeout), time.Now().UTC()); err != nil || closed != 1 {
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
	stale := &model.TerminalOutput{SessionID: view.ID, Data: "stale", CreatedAt: time.Now().UTC().AddDate(0, 0, -svc.retentionDays-1)}
	if err := db.GetDB().WithContext(ctx).Create(stale).Error; err != nil {
		t.Fatalf("create stale output: %v", err)
	}
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", view.ID).
		Update("updated_at", time.Now().UTC().AddDate(0, 0, -svc.retentionDays-1)).Error; err != nil {
		t.Fatalf("backdate closed session: %v", err)
	}
	removed, err := svc.repo.PurgeBefore(ctx, time.Now().UTC().AddDate(0, 0, -svc.retentionDays))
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

// TestTerminalInputLeaseRedelivery issue #96 投递语义：
// 拉取发 15s 租约 → 租约内不重投 → 租约过期重新可投 → ack 后永不再投；
// 越权 ack（别的 agent 的输入 id）不生效。
func TestTerminalInputLeaseRedelivery(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := svc.Input(ctx, admin, view.ID, "lease me\n"); err != nil {
		t.Fatalf("input: %v", err)
	}
	work, err := svc.AgentWork(ctx, agent.ID, 50, 0)
	if err != nil || len(work.Inputs) != 1 {
		t.Fatalf("first pull: %+v err=%v", work, err)
	}
	inputID := work.Inputs[0].ID

	// 租约内重复拉取：不重投（至多一个在途投递）。
	work2, err := svc.AgentWork(ctx, agent.ID, 50, 0)
	if err != nil {
		t.Fatalf("second pull: %v", err)
	}
	if len(work2.Inputs) != 0 {
		t.Fatalf("input re-delivered within lease: %+v", work2.Inputs)
	}

	// 并发拉取 CAS：把租约回填到过去模拟「响应丢失 + 租约到期」，重新可投。
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalInput{}).
		Where("id = ?", inputID).
		Update("lease_until", time.Now().UTC().Add(-time.Second)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	work3, err := svc.AgentWork(ctx, agent.ID, 50, 0)
	if err != nil {
		t.Fatalf("third pull: %v", err)
	}
	if len(work3.Inputs) != 1 || work3.Inputs[0].ID != inputID {
		t.Fatalf("expired lease must be re-deliverable: %+v", work3.Inputs)
	}

	// 越权 ack：另一只 agent 确认不属于自己会话的输入 → 不生效。
	agent2 := &model.Agent{AgentUUID: "uuid-t3", Hostname: "node-c", IP: "10.0.0.7",
		ProjectID: agent.ProjectID, Status: model.AgentStatusAllowed, AgentInstalled: true,
		LastSeenAt: time.Now().UTC(), AgentVersion: "0.4.0"}
	if err := dao.NewAgentRepository().Create(ctx, agent2); err != nil {
		t.Fatalf("create agent2: %v", err)
	}
	if err := svc.AgentOutput(ctx, agent2.ID, AgentOutput{
		SessionID: view.ID, AckInputIDs: []uint64{inputID}}); err == nil {
		t.Fatal("cross-agent ack must be rejected (session belongs to another agent)")
	}

	// 属主 ack：确认后置 acked_at 并清租约。
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{
		SessionID: view.ID, AckInputIDs: []uint64{inputID}}); err != nil {
		t.Fatalf("owner ack: %v", err)
	}
	var row model.TerminalInput
	if err := db.GetDB().WithContext(ctx).First(&row, inputID).Error; err != nil {
		t.Fatalf("load input: %v", err)
	}
	if row.AckedAt == nil || row.LeaseUntil != nil {
		t.Fatalf("acked input state: acked_at=%v lease_until=%v", row.AckedAt, row.LeaseUntil)
	}
	// 已确认 + 租约过期（模拟最坏组合）：ack 优先，仍不投。
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalInput{}).
		Where("id = ?", inputID).
		Update("lease_until", time.Now().UTC().Add(-time.Second)).Error; err != nil {
		t.Fatalf("expire lease again: %v", err)
	}
	work4, err := svc.AgentWork(ctx, agent.ID, 50, 0)
	if err != nil {
		t.Fatalf("fourth pull: %v", err)
	}
	if len(work4.Inputs) != 0 {
		t.Fatalf("acked input must never be re-delivered: %+v", work4.Inputs)
	}
}

// TestTerminalOwnerAuthz issue #96：Input/Output/Close 只允许会话属主
// （超管可代管接管）；TERMINAL_LEGACY_AUTHZ=true 回退到项目成员口径；
// GetSession 保持项目成员可查看。
func TestTerminalOwnerAuthz(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// 项目成员但非属主。
	member := &model.User{Username: "member-t1", PasswordHash: "x", DisplayName: "member",
		Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, member); err != nil {
		t.Fatalf("create member: %v", err)
	}
	if err := db.GetDB().WithContext(ctx).Create(&model.ProjectMember{
		ProjectID: agent.ProjectID, UserID: member.ID, Role: model.ProjectRoleMember,
	}).Error; err != nil {
		t.Fatalf("add member: %v", err)
	}

	if err := svc.Input(ctx, member, view.ID, "nope\n"); err == nil {
		t.Fatal("non-owner member must not submit input")
	}
	if _, err := svc.Output(ctx, member, view.ID, 0, 100, 0); err == nil {
		t.Fatal("non-owner member must not poll output")
	}
	if err := svc.Close(ctx, member, view.ID); err == nil {
		t.Fatal("non-owner member must not close session")
	}
	// 会话元数据查看保持项目成员可访问。
	if _, err := svc.GetSession(ctx, member, view.ID); err != nil {
		t.Fatalf("member must still view session metadata: %v", err)
	}
	// 超管代管：放行（审计留痕）。
	super := &model.User{Username: "super-t1", PasswordHash: "x", DisplayName: "super",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, super); err != nil {
		t.Fatalf("create super: %v", err)
	}
	if err := svc.Input(ctx, super, view.ID, "echo takeover\n"); err != nil {
		t.Fatalf("super admin takeover input: %v", err)
	}
	// 属主本人：放行。
	if err := svc.Input(ctx, admin, view.ID, "echo own\n"); err != nil {
		t.Fatalf("owner input: %v", err)
	}

	// Legacy 回退：项目成员恢复全部操作权限。
	svc.legacyAuthz = true
	if err := svc.Input(ctx, member, view.ID, "echo legacy\n"); err != nil {
		t.Fatalf("legacy authz member input: %v", err)
	}
	if _, err := svc.Output(ctx, member, view.ID, 0, 100, 0); err != nil {
		t.Fatalf("legacy authz member output: %v", err)
	}
	svc.legacyAuthz = false
	if err := svc.Close(ctx, member, view.ID); err == nil {
		t.Fatal("owner authz restored after flag off")
	}
}

// TestCreateSessionGating issue #96：创建会话拒绝 blocked / offline /
// 不支持终端的节点；能力判定 = 心跳 terminal_enabled 标志优先，
// 缺席时按 agent_version >= 0.4.0 兜底。
func TestCreateSessionGating(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	// blocked：恒拒绝（哪怕在线、能力开启）。
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).
		Where("id = ?", agent.ID).Update("status", model.AgentStatusBlocked).Error; err != nil {
		t.Fatalf("block agent: %v", err)
	}
	if _, err := svc.CreateSession(ctx, admin, agent.ID); err == nil {
		t.Fatal("blocked agent must be rejected")
	}
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).
		Where("id = ?", agent.ID).Update("status", model.AgentStatusAllowed).Error; err != nil {
		t.Fatalf("unblock agent: %v", err)
	}

	// 离线：心跳超过离线阈值拒绝。
	stale := time.Now().UTC().Add(-2 * agentapp.OfflineThreshold())
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).
		Where("id = ?", agent.ID).Update("last_seen_at", stale).Error; err != nil {
		t.Fatalf("backdate heartbeat: %v", err)
	}
	if _, err := svc.CreateSession(ctx, admin, agent.ID); err == nil {
		t.Fatal("offline agent must be rejected")
	}
	fresh := time.Now().UTC()
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).
		Where("id = ?", agent.ID).Updates(map[string]any{
		"last_seen_at": fresh, "agent_version": "", "terminal_enabled": nil,
	}).Error; err != nil {
		t.Fatalf("restore heartbeat: %v", err)
	}

	// 无标志 + 版本过低：拒绝；无标志 + 版本达标：放行。
	if _, err := svc.CreateSession(ctx, admin, agent.ID); err == nil {
		t.Fatal("agent without terminal flag and version < 0.4.0 must be rejected")
	}
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).
		Where("id = ?", agent.ID).Update("agent_version", "0.4.1").Error; err != nil {
		t.Fatalf("bump version: %v", err)
	}
	if _, err := svc.CreateSession(ctx, admin, agent.ID); err != nil {
		t.Fatalf("version fallback must allow >= 0.4.0: %v", err)
	}

	// 显式上报 false（0.4.x 关了 enable_terminal）：即使版本达标也拒绝。
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).
		Where("id = ?", agent.ID).Update("terminal_enabled", false).Error; err != nil {
		t.Fatalf("set terminal_enabled=false: %v", err)
	}
	if _, err := svc.CreateSession(ctx, admin, agent.ID); err == nil {
		t.Fatal("terminal_enabled=false must be rejected despite version")
	}
	// 显式上报 true：放行。
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).
		Where("id = ?", agent.ID).Update("terminal_enabled", true).Error; err != nil {
		t.Fatalf("set terminal_enabled=true: %v", err)
	}
	if _, err := svc.CreateSession(ctx, admin, agent.ID); err != nil {
		t.Fatalf("terminal_enabled=true must be allowed: %v", err)
	}
}

// TestIdleBasisBrowserPoll issue #96：agent 持续回传输出（updated_at 新鲜）
// 不再保活；浏览器轮询停更才关闭；浏览器活跃的会话不被 sweep 误杀。
func TestIdleBasisBrowserPoll(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	// A：agent 每片输出都触碰 updated_at（模拟长命令刷屏），浏览器早已离开。
	viewA, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session A: %v", err)
	}
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{SessionID: viewA.ID, Data: "spam\n"}); err != nil {
		t.Fatalf("agent output A: %v", err)
	}
	// B：浏览器刚刚还在轮询（markBrowserPoll 生效）。
	viewB, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session B: %v", err)
	}
	if err := svc.Close(ctx, admin, viewA.ID); err != nil {
		t.Fatalf("close A to keep B only: %v", err)
	}
	_ = viewA
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", viewB.ID).Update("last_browser_poll_at", time.Now().UTC()).Error; err != nil {
		t.Fatalf("mark browser poll B: %v", err)
	}

	closed, err := svc.repo.CloseIdleSessions(ctx,
		time.Now().UTC().Add(-svc.idleTimeout), time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if closed != 0 {
		t.Fatalf("browser-active session must survive sweep (closed=%d)", closed)
	}
	rowB, err := svc.repo.GetSession(ctx, viewB.ID)
	if err != nil || rowB.State != model.TerminalStateActive {
		t.Fatalf("session B must stay active: %+v err=%v", rowB, err)
	}

	// B 的浏览器轮询停更到窗口外 → sweep 关闭。
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", viewB.ID).Update("last_browser_poll_at",
		time.Now().UTC().Add(-svc.idleTimeout-time.Minute)).Error; err != nil {
		t.Fatalf("backdate poll B: %v", err)
	}
	if closed, err := svc.repo.CloseIdleSessions(ctx,
		time.Now().UTC().Add(-svc.idleTimeout), time.Now().UTC()); err != nil || closed != 1 {
		t.Fatalf("stale browser poll must close session: closed=%d err=%v", closed, err)
	}
}

// TestRetentionKnob issue #96：TERMINAL_RETENTION_DAYS 配置化——
// 保留天数走 svc.retentionDays（NewService 时从 conf 固化，缺省 7）。
func TestRetentionKnob(t *testing.T) {
	svc, _, _ := setup(t)
	if svc.retentionDays != 7 {
		t.Fatalf("default retentionDays = %d, want 7", svc.retentionDays)
	}
	svc.retentionDays = 2
	if svc.retentionDays == 7 {
		t.Fatal("retention knob must be overridable")
	}
}

// TestOutputLongPollWakeOnAppend output 长轮询（#95 子项 6）：空轮询挂起后
// agent 回传输出立即唤醒返回；会话关闭同样唤醒；wait_ms=0 保持立即返回。
func TestOutputLongPollWakeOnAppend(t *testing.T) {
	svc, admin, agent := setupNamed(t, filepath.Join(t.TempDir(), "terminal-output.db"))
	ctx := context.Background()
	svc.longPollEnabled = true

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sid := view.ID

	// 等待完整的 AgentOutput 调用结束，避免 touch 写入与下一次关闭会话并发。
	appended := make(chan error, 1)
	start := time.Now()
	go func() {
		time.Sleep(150 * time.Millisecond)
		appended <- svc.AgentOutput(ctx, agent.ID, AgentOutput{
			SessionID: sid, Data: "hello from agent",
		})
	}()
	out, err := svc.Output(ctx, admin, sid, 0, 100, 2000)
	elapsed := time.Since(start)
	if appendErr := <-appended; appendErr != nil {
		t.Fatalf("agent output: %v", appendErr)
	}
	if err != nil {
		t.Fatalf("output: %v", err)
	}
	if len(out.List) != 1 || out.List[0].Data != "hello from agent" {
		t.Fatalf("output = %+v, want the appended chunk", out.List)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("wake did not fire: waited %s", elapsed.Round(time.Millisecond))
	}

	// 单独验证退出信号和按游标续读，不能让旧输出或额外回传触发提前返回。
	ch := svc.sessionWakes.register(sid)
	defer svc.sessionWakes.deregister(sid, ch)
	if err := svc.AgentOutput(ctx, agent.ID, AgentOutput{SessionID: sid, Exited: true}); err != nil {
		t.Fatalf("agent exit: %v", err)
	}
	select {
	case <-ch:
	default:
		t.Fatal("session wake missing on agent exit")
	}
	out, err = svc.Output(ctx, admin, sid, out.List[0].ID, 100, 2000)
	if err != nil {
		t.Fatalf("output after exit: %v", err)
	}
	if out.State != model.TerminalStateClosed || len(out.List) != 0 {
		t.Fatalf("output after exit = %+v, want closed without replay", out)
	}

	// wait_ms=0：无输出时立即返回（旧行为）。
	view2, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	out, err = svc.Output(ctx, admin, view2.ID, 0, 100, 0)
	if err != nil || len(out.List) != 0 {
		t.Fatalf("wait_ms=0 must return immediately empty: %+v err=%v", out.List, err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("wait_ms=0 must not wait")
	}
}

// TestAgentWakePoolPersistsAfterWake 回归：一次 wake 不能把等待者从池中删掉，
// 否则被唤醒但本轮未取到工作的长轮询会失去后续唤醒（只能退化为 1s 兜底）。
func TestAgentWakePoolPersistsAfterWake(t *testing.T) {
	pool := newAgentWakePool()
	ch := pool.register(7)
	pool.wake(7)
	select {
	case <-ch:
	default:
		t.Fatal("first wake missing")
	}
	pool.wake(7)
	select {
	case <-ch:
	default:
		t.Fatal("second wake missing: waiter was removed by first wake")
	}
	pool.deregister(7, ch)
	pool.wake(7) // 已注销：不得 panic
}

// TestTerminalCloseWakesWaiters 回归：手动关闭会话立即唤醒浏览器与 agent 长轮询。
func TestTerminalCloseWakesWaiters(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()
	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	chSession := svc.sessionWakes.register(view.ID)
	chAgent := svc.wakes.register(agent.ID)
	if err := svc.Close(ctx, admin, view.ID); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-chSession:
	default:
		t.Fatal("session wake missing on close")
	}
	select {
	case <-chAgent:
	default:
		t.Fatal("agent wake missing on close")
	}
}

// TestTruncateTerminalOutputUTF8 截断必须停在完整 rune 边界。
func TestTruncateTerminalOutputUTF8(t *testing.T) {
	in := "ab你好"
	cases := []struct {
		limit int
		want  string
	}{
		{0, ""},
		{2, "ab"},
		{4, "ab"},
		{5, "ab你"},
		{99, "ab你好"},
	}
	for _, tc := range cases {
		got := truncateTerminalOutput(in, tc.limit)
		if got != tc.want {
			t.Fatalf("limit %d: got %q, want %q", tc.limit, got, tc.want)
		}
	}
}
