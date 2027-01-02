package job

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/artifact"
	"github.com/tuxbuddy/manage-service/internal/app/auth"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func newJobTestEnv(t *testing.T) (*Service, *model.User, uint64, []uint64) {
	t.Helper()
	return newJobDB(t, &conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"})
}
func newJobDB(t *testing.T, cfg *conf.DatabaseConfig) (*Service, *model.User, uint64, []uint64) {
	t.Helper()
	if err := db.Init(cfg); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth:     conf.AuthConfig{JWTSecret: "test-secret", TokenTTLHours: 1, AdminInitialPassword: "admin-test-pass"},
		Artifact: conf.ArtifactConfig{Root: t.TempDir(), MaxBytes: 8 << 20, ChunkBytes: 1 << 20, RetentionHours: 168, UploadGraceHours: 24},
		Agent:    conf.AgentConfig{OfflineThresholdSec: 180},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	ctx := context.Background()
	authSvc := auth.NewService()
	if _, err := authSvc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	projectSvc := project.NewService()
	proj, err := projectSvc.Create(ctx, admin, "作业测试项目", "job-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	agents := dao.NewAgentRepository()
	ids := make([]uint64, 0, 2)
	for i := 0; i < 2; i++ {
		a := &model.Agent{AgentUUID: "job-agent-" + string(rune('a'+i)), ProjectID: proj.ID,
			Hostname: "host-" + string(rune('a'+i)), IP: "10.0.0." + string(rune('1'+i)),
			WorkflowCapabilitiesJSON: `{"patch.assess":true,"patch.apply":true,"reboot":true,"file.distribute":true}`, AgentInstalled: true, OSFamily: "opencloudos", Arch: "x86_64", Status: model.AgentStatusAllowed,
			LastSeenAt: time.Now().UTC(), RegisteredAt: time.Now().UTC()}
		if err := agents.Create(ctx, a); err != nil {
			t.Fatalf("create agent: %v", err)
		}
		ids = append(ids, a.ID)
	}
	svc := NewService(opssvc.NewService(), artifact.NewService())
	return svc, admin, proj.ID, ids
}

func TestParseParamSchemaAndRenderParams(t *testing.T) {
	schema := `[{"name":"target","type":"string","required":true},
		{"name":"count","type":"number","default":3},
		{"name":"force","type":"bool"},
		{"name":"mode","type":"enum","enum":["fast","full"]}]`
	specs, err := ParseParamSchema(schema)
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	env, err := RenderParams(specs, map[string]any{"target": "/var", "force": true, "mode": "fast"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if env[ParamEnvKey("target")] != "/var" || env[ParamEnvKey("count")] != "3" ||
		env[ParamEnvKey("force")] != "true" || env[ParamEnvKey("mode")] != "fast" {
		t.Fatalf("unexpected env: %v", env)
	}
	if _, err := RenderParams(specs, map[string]any{}); err == nil {
		t.Fatal("expected required param error")
	}
	if _, err := RenderParams(specs, map[string]any{"target": "/var", "mode": "bad"}); err == nil {
		t.Fatal("expected enum error")
	}
	if _, err := RenderParams(specs, map[string]any{"target": "/var", "extra": 1}); err == nil {
		t.Fatal("expected unknown param error")
	}
	if _, err := ParseParamSchema(`[{"name":"1bad"}]`); err == nil {
		t.Fatal("expected invalid name error")
	}
}

func TestClassifyRisk(t *testing.T) {
	readOnly := ClassifyRisk("uptime\ndf -h", nil, "L0", nil)
	if readOnly.Blocked || readOnly.RequiresApproval || readOnly.Level != "L0" {
		t.Fatalf("readonly risk unexpected: %+v", readOnly)
	}
	blocked := ClassifyRisk("rm -rf / --no-preserve-root", nil, "L0", nil)
	if !blocked.Blocked {
		t.Fatalf("expected rm -rf / blocked: %+v", blocked)
	}
	reboot := ClassifyRisk("systemctl restart app && reboot", nil, "L0", nil)
	if reboot.Blocked || !reboot.RequiresApproval || reboot.Level != "L3" {
		t.Fatalf("expected reboot require approval: %+v", reboot)
	}
	custom := []*model.JobDangerRule{{Name: "touch-etc", Kind: model.JobRuleKindPath, Pattern: "/etc", Level: "L2", Action: model.JobRuleActionRequireApproval, Enabled: true}}
	assessed := ClassifyRisk("echo $JB_TARGET", map[string]string{"JB_TARGET": "/etc/hosts"}, "L0", custom)
	if !assessed.RequiresApproval || assessed.Level != "L2" {
		t.Fatalf("expected custom rule to lift risk: %+v", assessed)
	}
}

func TestScriptLifecycleRenderAndExecution(t *testing.T) {
	svc, admin, projectID, agentIDs := newJobTestEnv(t)
	ctx := context.Background()
	script, err := svc.CreateScript(ctx, admin, projectID, ScriptInput{
		Name: "巡检", Description: "只读巡检", Interpreter: "bash", RiskLevel: "L0",
		Content: "echo $JB_PATH\nuname -a", ParamSchema: json.RawMessage(`[{"name":"path","type":"string","default":"/var"}]`),
		DefaultTimeoutSec: 60,
	})
	if err != nil {
		t.Fatalf("create script: %v", err)
	}
	if script.CurrentVersion != 1 || len(script.Versions) != 1 {
		t.Fatalf("unexpected script versions: %+v", script)
	}
	render, err := svc.RenderScript(ctx, admin, projectID, script.ID, 0, map[string]any{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if render.Env["JB_PATH"] != "/var" || render.Risk.RequiresApproval || render.Interpreter != "bash" {
		t.Fatalf("unexpected render result: %+v", render)
	}
	// 发布 v2，默认执行使用 current_version。
	updated, err := svc.PublishScriptVersion(ctx, admin, projectID, script.ID, ScriptInput{
		Content: "echo v2", Interpreter: "bash", RiskLevel: "L0", DefaultTimeoutSec: 30,
	})
	if err != nil {
		t.Fatalf("publish v2: %v", err)
	}
	if updated.CurrentVersion != 2 {
		t.Fatalf("expected current version 2, got %d", updated.CurrentVersion)
	}
	preview, err := svc.PreviewTargets(ctx, admin, projectID, TargetSelector{AgentIDs: []uint64{agentIDs[0]}})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Total != 1 || preview.Online != 1 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	view, err := svc.CreateExecution(ctx, admin, projectID, ExecutionInput{
		JobType: "script", ScriptID: script.ID, Selector: TargetSelector{All: true},
	})
	if err != nil {
		t.Fatalf("create execution: %v", err)
	}
	if view.Status != model.JobExecRunning || len(view.Targets) != len(agentIDs) {
		t.Fatalf("unexpected execution: %+v", view)
	}
	if view.Targets[0].TaskID == 0 || view.Targets[0].OpsTargetID == 0 {
		t.Fatalf("execution target not bound to ops task: %+v", view.Targets[0])
	}
	opsSvc := opssvc.NewService()
	for _, tgt := range view.Targets {
		if leased, lerr := opsSvc.PullWithManifest(ctx, tgt.AgentID, 1, "file.distribute"); lerr != nil || len(leased) != 1 || leased[0].TargetID != tgt.OpsTargetID {
			t.Fatalf("lease %v %v", leased, lerr)
		}
		if err := opsSvc.Report(ctx, agentIDOf(tgt), tgt.OpsTargetID, "success", "ok",
			json.RawMessage(`{"exit_code":0,"stdout":"ok"}`)); err != nil {
			t.Fatalf("report ops target: %v", err)
		}
	}
	final, err := svc.ReconcileExecution(ctx, admin, projectID, view.ID)
	if err != nil {
		t.Fatalf("get execution: %v", err)
	}
	if final.Status != model.JobExecSucceeded || final.TargetSuccess != len(agentIDs) {
		t.Fatalf("expected succeeded execution: %+v", final)
	}
}

func agentIDOf(t ExecutionTargetView) uint64 { return t.AgentID }

func TestApprovalRequiredForDangerousScript(t *testing.T) {
	svc, admin, projectID, _ := newJobTestEnv(t)
	ctx := context.Background()
	script, err := svc.CreateScript(ctx, admin, projectID, ScriptInput{
		Name: "重启练习", Interpreter: "bash", RiskLevel: "L0",
		Content: "echo start && reboot",
	})
	if err != nil {
		t.Fatalf("create script: %v", err)
	}
	_, err = svc.CreateExecution(ctx, admin, projectID, ExecutionInput{Selector: TargetSelector{All: true}, JobType: "script", ScriptID: script.ID})
	if err == nil {
		t.Fatal("expected approval required error")
	}
	cred, err := svc.GrantApproval(ctx, admin, projectID, ApprovalGrantInput{Selector: TargetSelector{All: true}, JobType: "script", ScriptID: script.ID})
	if err != nil {
		t.Fatalf("grant approval: %v", err)
	}
	if cred.Token == "" || cred.Action != "job.execute" {
		t.Fatalf("bad credential: %+v", cred)
	}
	// 重放：第一次消费成功。
	view, err := svc.CreateExecution(ctx, admin, projectID, ExecutionInput{
		Selector: TargetSelector{All: true}, JobType: "script", ScriptID: script.ID, ApprovalToken: cred.Token,
	})
	if err != nil {
		t.Fatalf("create execution with approval: %v", err)
	}
	if view.RiskLevel != "L3" {
		t.Fatalf("expected L3 risk, got %s", view.RiskLevel)
	}
	// 第二次使用同一 token：应拒绝。
	_, err = svc.CreateExecution(ctx, admin, projectID, ExecutionInput{
		Selector: TargetSelector{All: true}, JobType: "script", ScriptID: script.ID, ApprovalToken: cred.Token,
	})
	if err == nil || !strings.Contains(err.Error(), "approval") {
		t.Fatalf("expected replay rejection, got %v", err)
	}
}

func TestPlaybookSequentialExecution(t *testing.T) {
	svc, admin, projectID, agentIDs := newJobTestEnv(t)
	ctx := context.Background()
	step1, err := svc.CreateScript(ctx, admin, projectID, ScriptInput{Name: "step1", Interpreter: "bash", Content: "echo one"})
	if err != nil {
		t.Fatalf("create step1: %v", err)
	}
	step2, err := svc.CreateScript(ctx, admin, projectID, ScriptInput{Name: "step2", Interpreter: "bash", Content: "echo two"})
	if err != nil {
		t.Fatalf("create step2: %v", err)
	}
	pb, err := svc.CreatePlaybook(ctx, admin, projectID, PlaybookInput{
		Name: "两步巡检",
		Steps: []StepInput{
			{Name: "one", StepType: "check", ScriptID: step1.ID},
			{Name: "two", StepType: "script", ScriptID: step2.ID},
		},
	})
	if err != nil {
		t.Fatalf("create playbook: %v", err)
	}
	if len(pb.Steps) != 2 || pb.RiskLevel != "L0" {
		t.Fatalf("unexpected playbook: %+v", pb)
	}
	view, err := svc.CreateExecution(ctx, admin, projectID, ExecutionInput{Selector: TargetSelector{All: true}, JobType: "playbook", PlaybookID: pb.ID})
	if err != nil {
		t.Fatalf("create playbook execution: %v", err)
	}
	if len(view.Steps) != 2 || view.CurrentStep != 1 {
		t.Fatalf("expected 2 steps at step 1: %+v", view)
	}
	opsSvc := opssvc.NewService()
	// 完成第一步。
	for _, tgt := range view.Targets {
		if leased, lerr := opsSvc.PullWithManifest(ctx, tgt.AgentID, 1, "file.distribute"); lerr != nil || len(leased) != 1 || leased[0].TargetID != tgt.OpsTargetID {
			t.Fatalf("lease %v %v", leased, lerr)
		}
		if err := opsSvc.Report(ctx, tgt.AgentID, tgt.OpsTargetID, "success", "ok",
			json.RawMessage(`{"exit_code":0}`)); err != nil {
			t.Fatalf("report step1: %v", err)
		}
	}
	view2, err := svc.ReconcileExecution(ctx, admin, projectID, view.ID)
	if err != nil {
		t.Fatalf("get after step1: %v", err)
	}
	if view2.CurrentStep != 2 || view2.Status != model.JobExecRunning {
		t.Fatalf("expected advance to step 2: %+v", view2)
	}
	if len(view2.Targets) != len(agentIDs) {
		t.Fatalf("targets lost after advance: %d", len(view2.Targets))
	}
	// 完成第二步。
	for _, tgt := range view2.Targets {
		if leased, lerr := opsSvc.PullWithManifest(ctx, tgt.AgentID, 1, "file.distribute"); lerr != nil || len(leased) != 1 || leased[0].TargetID != tgt.OpsTargetID {
			t.Fatalf("lease %v %v", leased, lerr)
		}
		if err := opsSvc.Report(ctx, tgt.AgentID, tgt.OpsTargetID, "success", "ok",
			json.RawMessage(`{"exit_code":0}`)); err != nil {
			t.Fatalf("report step2: %v", err)
		}
	}
	view3, err := svc.ReconcileExecution(ctx, admin, projectID, view.ID)
	if err != nil {
		t.Fatalf("get after step2: %v", err)
	}
	if view3.Status != model.JobExecSucceeded {
		t.Fatalf("expected succeeded playbook execution: %+v", view3)
	}
}

var _ = errors.New

func TestJobSchedulerFiresAndRespectsConcurrency(t *testing.T) {
	svc, admin, projectID, _ := newJobTestEnv(t)
	ctx := context.Background()
	script, err := svc.CreateScript(ctx, admin, projectID, ScriptInput{Name: "sched-step", Interpreter: "bash", Content: "echo hi"})
	if err != nil {
		t.Fatalf("create script: %v", err)
	}
	pb, err := svc.CreatePlaybook(ctx, admin, projectID, PlaybookInput{Name: "sched-pb",
		Steps: []StepInput{{Name: "one", StepType: "script", ScriptID: script.ID}}})
	if err != nil {
		t.Fatalf("create playbook: %v", err)
	}
	sel, err := svc.CreateSelector(ctx, admin, projectID, SelectorInput{Name: "all", Selector: TargetSelector{All: true}})
	if err != nil {
		t.Fatalf("create selector: %v", err)
	}
	enabled := true
	sched, err := svc.CreateSchedule(ctx, admin, projectID, ScheduleInput{Name: "每分钟",
		PlaybookID: pb.ID, TargetSelectorID: sel.ID, Cron: "* * * * *", Enabled: &enabled, ConcurrencyPolicy: "skip"})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	// 第一次 tick：只计算 next_run_at，不触发。
	if n, err := svc.RunDueSchedules(ctx, t0); err != nil || n != 0 {
		t.Fatalf("first tick: n=%d err=%v", n, err)
	}
	// 下一分钟到期：应创建 1 条执行。
	if n, err := svc.RunDueSchedules(ctx, t0.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("due tick: n=%d err=%v", n, err)
	}
	rows, total, err := svc.ListExecutions(ctx, admin, projectID, "", "", 1, 20)
	if err != nil || total != 1 || rows[0].ScheduleID != sched.ID || rows[0].TriggerSource != model.JobTriggerSchedule {
		t.Fatalf("unexpected scheduled execution: total=%d err=%v rows=%+v", total, err, rows)
	}
	if rows[0].Status != model.JobExecRunning {
		t.Fatalf("expected running execution, got %s", rows[0].Status)
	}
	// 下一分钟仍在运行：skip 策略应跳过。
	if n, err := svc.RunDueSchedules(ctx, t0.Add(2*time.Minute)); err != nil || n != 0 {
		t.Fatalf("skip tick: n=%d err=%v", n, err)
	}
}

func TestPlaybookExecutionParamsOverride(t *testing.T) {
	svc, admin, projectID, _ := newJobTestEnv(t)
	ctx := context.Background()
	script, err := svc.CreateScript(ctx, admin, projectID, ScriptInput{Name: "路径参数", Interpreter: "bash", RiskLevel: "L0",
		Content: "echo $JB_PATH", ParamSchema: json.RawMessage(`[{"name":"path","type":"string","required":true}]`)})
	if err != nil {
		t.Fatalf("create script: %v", err)
	}
	pb, err := svc.CreatePlaybook(ctx, admin, projectID, PlaybookInput{Name: "带参模板", Steps: []StepInput{
		{Name: "s1", StepType: "script", ScriptID: script.ID, Params: map[string]any{"path": "/var"}},
	}})
	if err != nil {
		t.Fatalf("create playbook: %v", err)
	}
	// 未在任何步骤 schema 中声明的执行参数应被拒绝。
	if _, err := svc.CreateExecution(ctx, admin, projectID, ExecutionInput{Selector: TargetSelector{All: true}, JobType: "playbook", PlaybookID: pb.ID,
		Params: map[string]any{"nope": "x"}}); err == nil || !strings.Contains(err.Error(), "unknown playbook param") {
		t.Fatalf("expected unknown playbook param error, got %v", err)
	}
	view, err := svc.CreateExecution(ctx, admin, projectID, ExecutionInput{Selector: TargetSelector{All: true}, JobType: "playbook", PlaybookID: pb.ID,
		Params: map[string]any{"path": "/opt"}})
	if err != nil {
		t.Fatalf("create execution with params: %v", err)
	}
	if len(view.Targets) == 0 {
		t.Fatal("no targets")
	}
	task, err := dao.NewOpsTaskRepository().GetTask(ctx, view.Targets[0].TaskID)
	if err != nil {
		t.Fatalf("load ops task: %v", err)
	}
	if !strings.Contains(task.PayloadJSON, `"JB_PATH":"/opt"`) {
		t.Fatalf("expected execution param override in ops payload, got %s", task.PayloadJSON)
	}
}

func TestPlaybookFileStep(t *testing.T) {
	svc, admin, projectID, _ := newJobTestEnv(t)
	ctx := context.Background()
	artSvc := artifact.NewService()
	art, err := artSvc.Save(ctx, admin, projectID, "配置文件", "app.conf", "text/plain", strings.NewReader("k=v\n"), 4)
	if err != nil {
		t.Fatalf("save artifact: %v", err)
	}
	script, err := svc.CreateScript(ctx, admin, projectID, ScriptInput{Name: "step1", Interpreter: "bash", RiskLevel: "L0", Content: "echo one"})
	if err != nil {
		t.Fatalf("create script: %v", err)
	}
	pb, err := svc.CreatePlaybook(ctx, admin, projectID, PlaybookInput{Name: "含文件步骤", Steps: []StepInput{
		{Name: "one", StepType: "script", ScriptID: script.ID},
		{Name: "conf", StepType: "file", ArtifactID: art.ID, TargetPath: "/etc/app/app.conf"},
	}})
	if err != nil {
		t.Fatalf("create playbook: %v", err)
	}
	preview, err := svc.PreviewExecution(ctx, admin, projectID, ExecutionInput{PlaybookID: pb.ID, Selector: TargetSelector{All: true}})
	if err != nil || len(preview.Actions) != 2 || preview.Actions[0].ScriptID != script.ID || preview.Actions[1].SHA256 != art.SHA256 || preview.Actions[1].TargetPath != "/etc/app/app.conf" {
		t.Fatalf("invalid step preview %v: %v", preview, err)
	}
	rule, err := svc.CreateDangerRule(ctx, admin, projectID, DangerRuleInput{Name: "no overwrite", Kind: "path", Pattern: "/etc/app/", Level: "L3", Action: "deny"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.GrantApproval(ctx, admin, projectID, ApprovalGrantInput{PlaybookID: pb.ID, Selector: TargetSelector{All: true}}); err == nil {
		t.Fatal("file path deny was bypassed")
	}
	if err = svc.DeleteDangerRule(ctx, admin, projectID, rule.ID); err != nil {
		t.Fatal(err)
	}
	if pb.RiskLevel != model.JobRiskL2 {
		t.Fatalf("file step should raise playbook risk to L2, got %s", pb.RiskLevel)
	}
	if _, err := svc.CreateExecution(ctx, admin, projectID, ExecutionInput{Selector: TargetSelector{All: true}, JobType: "playbook", PlaybookID: pb.ID}); err == nil {
		t.Fatal("expected approval required for L2 playbook")
	}
	cred, err := svc.GrantApproval(ctx, admin, projectID, ApprovalGrantInput{Selector: TargetSelector{All: true}, JobType: "playbook", PlaybookID: pb.ID})
	if err != nil {
		t.Fatalf("grant approval: %v", err)
	}
	view, err := svc.CreateExecution(ctx, admin, projectID, ExecutionInput{Selector: TargetSelector{All: true}, JobType: "playbook", PlaybookID: pb.ID, ApprovalToken: cred.Token})
	if err != nil {
		t.Fatalf("create execution: %v", err)
	}
	if len(view.Steps) != 2 || view.CurrentStep != 1 {
		t.Fatalf("unexpected steps: %+v", view.Steps)
	}
	opsSvc := opssvc.NewService()
	for _, tgt := range view.Targets {
		if leased, lerr := opsSvc.PullWithManifest(ctx, tgt.AgentID, 1, "file.distribute"); lerr != nil || len(leased) != 1 || leased[0].TargetID != tgt.OpsTargetID {
			t.Fatalf("lease %v %v", leased, lerr)
		}
		if err := opsSvc.Report(ctx, tgt.AgentID, tgt.OpsTargetID, "success", "ok", json.RawMessage(`{"exit_code":0}`)); err != nil {
			t.Fatalf("report step1: %v", err)
		}
	}
	view2, err := svc.ReconcileExecution(ctx, admin, projectID, view.ID)
	if err != nil {
		t.Fatalf("get after step1: %v", err)
	}
	if view2.CurrentStep != 2 {
		t.Fatalf("expected advance to step 2: %+v", view2.CurrentStep)
	}
	task, err := dao.NewOpsTaskRepository().GetTask(ctx, view2.Targets[0].TaskID)
	if err != nil {
		t.Fatalf("load ops task: %v", err)
	}
	if task.Action != model.OpsActionFileDistribute || !strings.Contains(task.PayloadJSON, `"/etc/app/app.conf"`) {
		t.Fatalf("expected file_distribute task, got action=%s payload=%s", task.Action, task.PayloadJSON)
	}
}
