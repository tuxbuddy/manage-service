package terminal

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func setup(t *testing.T) (*Service, *model.User, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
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
	work, err := svc.AgentWork(ctx, agent.ID, 50)
	if err != nil {
		t.Fatalf("agent work: %v", err)
	}
	if len(work.Sessions) != 1 || work.Sessions[0] != view.ID || len(work.Inputs) != 1 || work.Inputs[0].Data != "echo hi\n" {
		t.Fatalf("unexpected work: %+v", work)
	}
	work2, err := svc.AgentWork(ctx, agent.ID, 50)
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

// TestTerminalIdleCloseAndRetention 空闲兜底关闭与保留期清理。
func TestTerminalIdleCloseAndRetention(t *testing.T) {
	svc, admin, agent := setup(t)
	ctx := context.Background()

	view, err := svc.CreateSession(ctx, admin, agent.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// 会话 updated_at 回填到空闲窗口之外 → 下一次 AgentWork 拉取应关闭它。
	if err := db.GetDB().WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", view.ID).
		Update("updated_at", time.Now().UTC().Add(-terminalIdleTimeout-time.Minute)).Error; err != nil {
		t.Fatalf("backdate session: %v", err)
	}
	work, err := svc.AgentWork(ctx, agent.ID, 50)
	if err != nil {
		t.Fatalf("agent work: %v", err)
	}
	if len(work.Sessions) != 0 {
		t.Fatalf("idle session should be closed, got %+v", work.Sessions)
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
