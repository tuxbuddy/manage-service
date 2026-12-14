package command

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type testEnv struct {
	svc        *Service
	projectSvc *projectsvc.Service
	admin      *model.User
	alice      *model.User
	bob        *model.User
	projectID  uint64
	agentID    uint64
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{
			JWTSecret:            "unit-test-secret",
			TokenTTLHours:        1,
			AdminInitialPassword: "admin-test-pass",
		},
		Command: conf.CommandConfig{
			DefaultTimeoutSec: 30,
			MaxTimeoutSec:     300,
			MaxOutputBytes:    64,
			PendingTTLMinutes: 60,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	authService := authsvc.NewService()
	if _, err := authService.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	users := dao.NewUserRepository()
	admin, err := users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	makeUser := func(name string) *model.User {
		if _, err := authService.CreateUser(ctx, admin, authsvc.CreateUserInput{
			Username: name, Password: name + "-pass", DisplayName: name,
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		user, err := users.GetByUsername(ctx, name)
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return user
	}
	alice := makeUser("alice")
	bob := makeUser("bob")

	projectSvc := projectsvc.NewService()
	project, err := projectSvc.Create(ctx, alice, "命令测试项目", "command-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := projectSvc.AddMember(ctx, alice, project.ID, bob.ID, model.ProjectRoleMember); err != nil {
		t.Fatalf("add bob: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{
		AgentUUID: "uuid-command-test", ProjectID: project.ID, Hostname: "node-a", IP: "10.0.0.11",
		OSFamily: "rhel", Arch: "x86_64", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return &testEnv{
		svc:        NewService(),
		projectSvc: projectSvc,
		admin:      admin,
		alice:      alice,
		bob:        bob,
		projectID:  project.ID,
		agentID:    agent.ID,
	}
}

func assertBizCode(t *testing.T, err error, code int) {
	t.Helper()
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("expected BizError, got %v", err)
	}
	if biz.BizCode != code {
		t.Fatalf("code = %d, want %d (%v)", biz.BizCode, code, err)
	}
}

func TestRenderQuotesParams(t *testing.T) {
	params := []Param{{Name: "target", Type: ParamTypeInput, Required: true}}
	rendered, err := Render("ping -c 4 {target}", params, map[string]string{"target": "example.com; rm -rf /"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(rendered, `'example.com; rm -rf /'`) {
		t.Fatalf("value was not quoted: %s", rendered)
	}
	if _, err := Render("ping {target}", params, nil); err == nil {
		t.Fatal("missing required param accepted")
	}
}

func TestRenderRejectsUnknownListValue(t *testing.T) {
	params := []Param{{Name: "lines", Type: ParamTypeList, Default: "10", Options: []string{"10", "20"}}}
	if _, err := Render("head -n {lines}", params, map[string]string{"lines": "999"}); err == nil {
		t.Fatal("invalid list value accepted")
	}
	rendered, err := Render("head -n {lines}", params, nil)
	if err != nil || !strings.Contains(rendered, "'10'") {
		t.Fatalf("default value not used: %q %v", rendered, err)
	}
}

func TestValidateContentRejectsUndefinedPlaceholder(t *testing.T) {
	if err := ValidateContent("echo {missing}", nil); err == nil {
		t.Fatal("undefined placeholder accepted")
	}
	if err := ValidateContent("echo ok", nil); err != nil {
		t.Fatalf("plain command rejected: %v", err)
	}
}

func TestSeedBuiltinsIdempotent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	created, err := env.svc.SeedBuiltins(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if created == 0 {
		t.Fatal("expected builtins to be created")
	}
	createdAgain, err := env.svc.SeedBuiltins(ctx)
	if err != nil {
		t.Fatalf("seed again: %v", err)
	}
	if createdAgain != 0 {
		t.Fatalf("second seed created %d", createdAgain)
	}
	views, total, _, _, err := env.svc.List(ctx, env.alice, env.projectID, 1, 50, "", "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != int64(created) || len(views) != created {
		t.Fatalf("list total = %d len = %d, want %d", total, len(views), created)
	}
}

func TestCustomCommandLifecycleAndRun(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	view, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Type: "custom", Domain: "测试", Title: "回显参数", Detail: "echo",
		Content: "echo {word}", Params: []Param{{Name: "word", Type: ParamTypeInput, Required: true}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.ProjectID != env.projectID || view.Builtin {
		t.Fatalf("unexpected view: %+v", view)
	}
	if _, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "回显参数", Content: "echo x",
	}); err == nil {
		t.Fatal("duplicate title accepted")
	}

	actions, err := env.svc.Run(ctx, env.bob, env.projectID, view.ID, []uint64{env.agentID},
		map[string]string{"word": "hello world"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(actions) != 1 || actions[0].Status != model.CommandActionPending {
		t.Fatalf("unexpected actions: %+v", actions)
	}
	if actions[0].CommandLine != "echo 'hello world'" {
		t.Fatalf("command line = %q", actions[0].CommandLine)
	}
	// issue #6：视图快照稳定资源标识（agent uuid），不随 IP 漂移。
	if actions[0].AgentResourceID != "uuid-command-test" {
		t.Fatalf("agent_resource_id = %q", actions[0].AgentResourceID)
	}

	tasks, err := env.svc.PullAgentTasks(ctx, env.agentID, 5)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if len(tasks) != 1 || tasks[0].ActionID != actions[0].ID {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}
	again, err := env.svc.PullAgentTasks(ctx, env.agentID, 5)
	if err != nil || len(again) != 0 {
		t.Fatalf("second pull = %+v err %v", again, err)
	}

	if err := env.svc.ReportAgentTask(ctx, env.agentID, tasks[0].ActionID, ReportInput{
		Status: model.CommandActionSuccess, ExitCode: 0, Output: "hello world\n",
		StartedAt: time.Now().Unix(), FinishedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	detail, err := env.svc.GetAction(ctx, env.alice, actions[0].ID)
	if err != nil {
		t.Fatalf("get action: %v", err)
	}
	if detail.Status != model.CommandActionSuccess || detail.Output != "hello world\n" {
		t.Fatalf("unexpected detail: %+v", detail)
	}
}

func TestRunRequiresMembershipAndValidCommand(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "echo", Content: "echo ok",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	other, err := env.projectSvc.Create(ctx, env.alice, "另一个项目", "other", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := env.svc.Run(ctx, env.alice, other.ID, cmd.ID, []uint64{env.agentID}, nil); err == nil {
		t.Fatal("cross-project command run accepted")
	}
	outsider := &model.User{ID: 9999, Username: "outsider"}
	if _, _, _, _, err := env.svc.List(ctx, outsider, env.projectID, 1, 20, "", "", ""); err == nil {
		t.Fatal("outsider list accepted")
	}
}

func TestUpdateAndDeletePermission(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "echo", Content: "echo ok",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := env.svc.Update(ctx, env.bob, cmd.ID, UpdateInput{Title: "hacked", Content: "echo x"}); err == nil {
		t.Fatal("non-creator member update accepted")
	}
	if _, err := env.svc.Update(ctx, env.admin, cmd.ID, UpdateInput{Title: "admin-edit", Content: "echo admin"}); err != nil {
		t.Fatalf("admin update: %v", err)
	}
	if err := env.svc.Delete(ctx, env.bob, cmd.ID); err == nil {
		t.Fatal("non-creator member delete accepted")
	}
	if err := env.svc.Delete(ctx, env.alice, cmd.ID); err != nil {
		t.Fatalf("creator delete: %v", err)
	}
}

func TestBuiltinIsReadOnly(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	if _, err := env.svc.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	views, _, _, _, err := env.svc.List(ctx, env.admin, env.projectID, 1, 10, "", "", "")
	if err != nil || len(views) == 0 {
		t.Fatalf("list: %v", err)
	}
	builtin := views[0]
	if !builtin.Builtin {
		t.Fatalf("expected builtin first: %+v", builtin)
	}
	if _, err := env.svc.Update(ctx, env.admin, builtin.ID, UpdateInput{Title: "x", Content: "echo x"}); err == nil {
		t.Fatal("builtin update accepted")
	}
	if err := env.svc.Delete(ctx, env.admin, builtin.ID); err == nil {
		t.Fatal("builtin delete accepted")
	}
}

func TestReportTruncatesOutputAndMarksTimeout(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{Title: "long", Content: "echo x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	actions, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{env.agentID}, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := env.svc.PullAgentTasks(ctx, env.agentID, 1); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if err := env.svc.ReportAgentTask(ctx, env.agentID, actions[0].ID, ReportInput{
		Status: model.CommandActionSuccess, ExitCode: 3, Output: strings.Repeat("x", 200),
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	detail, err := env.svc.GetAction(ctx, env.alice, actions[0].ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !detail.OutputTruncated || len(detail.Output) > 64+len("\n...[output truncated]") {
		t.Fatalf("output not truncated: len=%d", len(detail.Output))
	}
	if detail.Status != model.CommandActionFailed {
		t.Fatalf("non-zero exit status = %s (%s)", detail.Status, detail.Error)
	}
	// 重复回传是幂等的：终态记录不会被覆盖。
	if err := env.svc.ReportAgentTask(ctx, env.agentID, actions[0].ID, ReportInput{
		Status: model.CommandActionSuccess, ExitCode: 0, Output: "second",
	}); err != nil {
		t.Fatalf("duplicate report: %v", err)
	}
	detail, _ = env.svc.GetAction(ctx, env.alice, actions[0].ID)
	if detail.Status != model.CommandActionFailed || detail.ExitCode != 3 {
		t.Fatalf("duplicate report overwrote terminal state: %+v", detail)
	}
}

func TestReapPendingTimeout(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{Title: "echo", Content: "echo ok"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	actions, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{env.agentID}, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	old := time.Now().UTC().Add(-2 * time.Hour)
	if err := db.GetDB().Model(&model.CommandAction{}).Where("id = ?", actions[0].ID).
		Update("created_at", old).Error; err != nil {
		t.Fatalf("age action: %v", err)
	}
	// 收割已按 30s 节流，测试直接强制执行一次。
	env.svc.ReapNow(ctx)
	views, _, _, _, err := env.svc.ListActions(ctx, env.alice, env.projectID, ActionFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("list actions: %v", err)
	}
	if len(views) != 1 || views[0].Status != model.CommandActionTimeout {
		t.Fatalf("action not reaped: %+v", views)
	}
}

func TestUpdateCanClearAllParams(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "with-param", Content: "echo {word}",
		Params: []Param{{Name: "word", Type: ParamTypeInput, Required: true}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// nil 表示沿用旧参数。
	kept, err := env.svc.Update(ctx, env.alice, cmd.ID, UpdateInput{Title: "with-param", Content: "echo {word}"})
	if err != nil {
		t.Fatalf("update nil params: %v", err)
	}
	if len(kept.Params) != 1 {
		t.Fatalf("nil params should keep existing, got %+v", kept.Params)
	}
	// 空切片表示显式清空。
	cleared, err := env.svc.Update(ctx, env.alice, cmd.ID, UpdateInput{
		Title: "with-param", Content: "echo fixed", Params: []Param{},
	})
	if err != nil {
		t.Fatalf("update empty params: %v", err)
	}
	if len(cleared.Params) != 0 {
		t.Fatalf("params not cleared: %+v", cleared.Params)
	}
}

// TestUpdateAcceptsPartialPatch 覆盖 PATCH 部分更新语义：
// 只传需要改的字段时，其余字段（title/content/type/domain/params）都应沿用原值。
//
// 修复前 Update 只对 type/domain/params 做沿用处理，title 与 content 缺失会直接被
// 当成整包提交校验，返回 "title is required" / "command content is required"，
// 使「只改描述」「只改超时」这类部分更新无法完成。
func TestUpdateAcceptsPartialPatch(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Type: "custom", Domain: "测试", Title: "partial", Detail: "old",
		Content: "echo {word}", Params: []Param{{Name: "word", Type: ParamTypeInput, Required: true}},
		TimeoutSec: 30,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := env.svc.Update(ctx, env.alice, cmd.ID, UpdateInput{Detail: "only-detail"})
	if err != nil {
		t.Fatalf("partial update: %v", err)
	}
	if got.Detail != "only-detail" {
		t.Fatalf("detail = %q", got.Detail)
	}
	if got.Title != cmd.Title || got.Content != cmd.Content {
		t.Fatalf("title/content should be kept: %q %q", got.Title, got.Content)
	}
	if got.Type != cmd.Type || got.Domain != cmd.Domain || got.TimeoutSec != cmd.TimeoutSec {
		t.Fatalf("type/domain/timeout should be kept: %+v", got)
	}
	if len(got.Params) != 1 {
		t.Fatalf("params should be kept: %+v", got.Params)
	}

	// 只改 title 时 content 仍沿用原值，且仍能做重名冲突检测。
	if _, err := env.svc.Update(ctx, env.alice, cmd.ID, UpdateInput{Title: "renamed"}); err != nil {
		t.Fatalf("rename only: %v", err)
	}
	renamed, err := env.svc.Get(ctx, env.alice, cmd.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if renamed.Title != "renamed" || renamed.Content != cmd.Content {
		t.Fatalf("unexpected after rename: %+v", renamed)
	}
	other, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{Title: "other", Content: "echo x"})
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	if _, err := env.svc.Update(ctx, env.alice, other.ID, UpdateInput{Title: "renamed"}); err == nil {
		t.Fatal("duplicate title accepted on partial update")
	}
}

func TestRunScopesAgentsByProjectAndMaintainer(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "scope-check", Content: "echo ok",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	agents := dao.NewAgentRepository()
	// 配置负责人后，普通成员 bob 不得操作。
	if err := agents.UpdateFields(ctx, env.agentID, map[string]any{"maintainer": "alice"}); err != nil {
		t.Fatalf("set maintainer: %v", err)
	}
	if _, err := env.svc.Run(ctx, env.bob, env.projectID, cmd.ID, []uint64{env.agentID}, nil); err == nil {
		t.Fatal("non-maintainer member run accepted")
	}
	if _, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{env.agentID}, nil); err != nil {
		t.Fatalf("maintainer run: %v", err)
	}

	// 其他项目的节点不允许跨项目执行。
	otherProject, err := env.projectSvc.Create(ctx, env.alice, "另一个项目", "other-scope", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	otherAgent := &model.Agent{
		AgentUUID: "uuid-other", ProjectID: otherProject.ID, Hostname: "other",
		IP: "10.0.0.12", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now,
	}
	if err := agents.Create(ctx, otherAgent); err != nil {
		t.Fatalf("create other agent: %v", err)
	}
	if _, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{otherAgent.ID}, nil); err == nil {
		t.Fatal("cross-project agent run accepted")
	}

	// blocked 节点不能拉取命令任务（共享令牌/开放模式也由 service 兜底）。
	if err := agents.UpdateStatus(ctx, env.agentID, model.AgentStatusBlocked); err != nil {
		t.Fatalf("block: %v", err)
	}
	if _, err := env.svc.PullAgentTasks(ctx, env.agentID, 5); err == nil {
		t.Fatal("blocked agent pulled tasks")
	}
}

// TestReportDeniedIsTerminalFailedWithReason 覆盖 manage-agent#29 的回执契约：
// 节点本地策略/特权面白名单拒绝执行时 agent 回传 status=denied，控制面必须
// 当场落 failed 并保留 DENIED_BY_* 原因。
//
// 修复前这里返回 400，agent 把回执留在 outbox 里按指数退避无限重发（实测
// 11 次、跨 1 小时），控制面租约到期后收割成 unknown，工作台于是显示
// 「执行结果未知：节点已领取但控制面未在超时内收到回传（节点可能已执行成功）」
// ——对一条根本没执行的命令是彻底的谎报。
func TestReportDeniedIsTerminalFailedWithReason(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "查看审计事件", Content: "ausearch -k demo -ts recent -i",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	actions, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{env.agentID}, nil)
	if err != nil || len(actions) != 1 {
		t.Fatalf("run: %+v err %v", actions, err)
	}
	tasks, err := env.svc.PullAgentTasks(ctx, env.agentID, 5)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("pull: %+v err %v", tasks, err)
	}
	reason := "DENIED_BY_HOST_WHITELIST: command contains shell metacharacters"
	if err := env.svc.ReportAgentTask(ctx, env.agentID, tasks[0].ActionID, ReportInput{
		Status: model.CommandActionDenied, Error: reason,
		StartedAt: time.Now().Unix(), FinishedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("denied report rejected: %v", err)
	}
	detail, err := env.svc.GetAction(ctx, env.alice, actions[0].ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if detail.Status != model.CommandActionFailed {
		t.Fatalf("denied status = %s, want %s", detail.Status, model.CommandActionFailed)
	}
	if !strings.Contains(detail.Error, "DENIED_BY_HOST_WHITELIST") {
		t.Fatalf("denied reason lost: %q", detail.Error)
	}
	if detail.ExitCode != -1 {
		t.Fatalf("denied exit code = %d, want -1 (never executed)", detail.ExitCode)
	}
	// 终态不可被重复回执覆盖（幂等），也不再需要任何对账。
	if err := env.svc.ReportAgentTask(ctx, env.agentID, tasks[0].ActionID, ReportInput{
		Status: model.CommandActionSuccess, ExitCode: 0,
	}); err != nil {
		t.Fatalf("duplicate report: %v", err)
	}
	detail, _ = env.svc.GetAction(ctx, env.alice, actions[0].ID)
	if detail.Status != model.CommandActionFailed {
		t.Fatalf("duplicate report overwrote denied state: %+v", detail)
	}
}

// TestReportDeniedWithoutReasonFallsBack 确认 agent 没带原因时控制面补兜底文案，
// 而不是落一行「failed 但原因为空」的记录（前端无法给出可操作提示）。
func TestReportDeniedWithoutReasonFallsBack(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cmd, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{Title: "df", Content: "df -h"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	actions, err := env.svc.Run(ctx, env.alice, env.projectID, cmd.ID, []uint64{env.agentID}, nil)
	if err != nil || len(actions) != 1 {
		t.Fatalf("run: %+v err %v", actions, err)
	}
	tasks, err := env.svc.PullAgentTasks(ctx, env.agentID, 5)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("pull: %+v err %v", tasks, err)
	}
	if err := env.svc.ReportAgentTask(ctx, env.agentID, tasks[0].ActionID, ReportInput{
		Status: model.CommandActionDenied,
	}); err != nil {
		t.Fatalf("denied report rejected: %v", err)
	}
	detail, err := env.svc.GetAction(ctx, env.alice, actions[0].ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(detail.Error, "DENIED_BY_LOCAL_POLICY") {
		t.Fatalf("fallback reason missing: %q", detail.Error)
	}
}
