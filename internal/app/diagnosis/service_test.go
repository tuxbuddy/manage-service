package diagnosis

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	ekitmetrics "github.com/oekit/metrics"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	"github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setup 每用例独立内存库 + 固定管理员/项目/在线节点。
func setup(t *testing.T) (*Service, *model.User, *model.Project, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Diagnosis: conf.DiagnosisConfig{
			DefaultDurationSec: 60, MaxDurationSec: 600,
			MaxEvidenceBytes: 4 << 10, ResultTTLHours: 72,
			LeaseGraceSec: 1, PendingTTLMinutes: 1,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	member := &model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project, member); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-diag-1", ProjectID: project.ID, Hostname: "node-1",
		IP: "10.0.0.9", MAC: "aa:bb:cc:dd:ee:09", Status: model.AgentStatusAllowed,
		AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return NewService(), admin, project, agent
}

// auditCount 统计诊断模块审计条目数（按 resource_type 过滤；
// resourceID 非空时进一步按 resource_id 过滤）。
func auditCount(t *testing.T, ctx context.Context, resourceID string) int64 {
	t.Helper()
	query := db.GetDB().Model(&model.AuditLog{}).Where("resource_type = ?", "diagnosis_task")
	if resourceID != "" {
		query = query.Where("resource_id = ?", resourceID)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		t.Fatalf("count audit: %v", err)
	}
	return total
}

func TestCreateWhitelistAndAudit(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()

	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile,
		DurationSec: 60, Params: json.RawMessage(`{"pid":123}`), Approved: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.Status != model.DiagnosisTaskPending || view.DurationSec != 60 {
		t.Fatalf("view = %+v", view)
	}
	// 稳定资源标识：agent uuid（IP 变更不影响引用）。
	if view.ResourceID != "uuid-diag-1" {
		t.Fatalf("resource_id = %q", view.ResourceID)
	}
	if view.RiskLevel != model.DiagnosisRiskMedium ||
		view.RequiredCapability != "ebpf.oncpu" {
		t.Fatalf("risk/capability = %q/%q", view.RiskLevel, view.RequiredCapability)
	}
	// 节点未上报插件清单（setup 未造 inventory）⇒ 能力未知，放行并标注。
	if view.CapabilityState != model.DiagnosisCapabilityUnknown {
		t.Fatalf("capability_state = %q, want unknown", view.CapabilityState)
	}
	if auditCount(t, ctx, "") == 0 {
		t.Fatal("create audit entry missing")
	}
}

func TestCreateRejectionsAudited(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	before := auditCount(t, ctx, "")

	cases := []struct {
		name string
		in   CreateInput
	}{
		{"非白名单模板", CreateInput{AgentID: agent.ID, Template: "run_bpf_bytes", Approved: true}},
		{"缺失审批", CreateInput{AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile}},
		{"时长超上限", CreateInput{AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile,
			DurationSec: 9999, Approved: true}},
		{"参数非对象", CreateInput{AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile,
			Params: json.RawMessage(`[1,2]`), Approved: true}},
		{"目标不存在", CreateInput{AgentID: 424242, Template: model.DiagnosisTemplateCPUProfile, Approved: true}},
	}
	for _, tc := range cases {
		if _, err := svc.Create(ctx, admin, project.ID, tc.in); err == nil {
			t.Fatalf("%s: expected rejection", tc.name)
		}
	}
	if got := auditCount(t, ctx, ""); got-before < int64(len(cases)) {
		t.Fatalf("rejection audits = %d, want >= %d", got-before, len(cases))
	}
}

func TestHighRiskRequiresSuperAdmin(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	// 普通项目成员（非超管、项目管理员）：net_path 高危模板应被拒。
	normal := &model.User{Username: "op", PasswordHash: "x", DisplayName: "op",
		Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, normal); err != nil {
		t.Fatal(err)
	}
	if err := dao.NewProjectRepository().AddMember(ctx, &model.ProjectMember{
		ProjectID: project.ID, UserID: normal.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, normal, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath, Approved: true,
	}); err == nil {
		t.Fatal("high-risk template accepted without super admin")
	}
	// 布尔位对高危无效（manage-service#48：审批载体升级为一次性凭证）。
	_, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath, Approved: true,
	})
	if err == nil || !strings.Contains(err.Error(), "approval credential") {
		t.Fatalf("high-risk boolean approval should be rejected, got %v", err)
	}
	// 超管签发凭证后放行（凭证绑定执行参数）。
	grant, gerr := svc.GrantApproval(ctx, admin, project.ID, GrantInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{"iface":"eth0"}`),
	})
	if gerr != nil {
		t.Fatalf("grant approval: %v", gerr)
	}
	if _, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{"iface":"eth0"}`),
		ApprovalToken: grant.Token,
	}); err != nil {
		t.Fatalf("super admin high-risk create with credential: %v", err)
	}
}

func TestPullClaimAndResultWithArtifact(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()

	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile,
		DurationSec: 30, Approved: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	pulled, err := svc.Pull(ctx, agent.ID, 5)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if len(pulled.List) != 1 || len(pulled.Unloads) != 0 {
		t.Fatalf("pull = %+v", pulled)
	}
	task0 := pulled.List[0]
	if task0.TaskID != view.ID || task0.Template != model.DiagnosisTemplateCPUProfile ||
		task0.DurationSec != 30 || task0.RequiredCapability != "ebpf.oncpu" {
		t.Fatalf("agent task = %+v", task0)
	}
	got, err := svc.Get(ctx, admin, view.ID)
	if err != nil || got.Status != model.DiagnosisTaskLeased {
		t.Fatalf("after pull status = %+v err=%v", got, err)
	}

	// 制品先经既有 artifact 通道落库（节点用 POST /agents/:id/artifacts）。
	artifact := &model.Artifact{Name: "flamegraph", Filename: "cpu.svg", SHA256: "abc123",
		Size: 4567, StoragePath: "/tmp/unused", CreatedAt: time.Now().UTC()}
	if err := dao.NewArtifactRepository().Create(ctx, artifact); err != nil {
		t.Fatal(err)
	}
	if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
		Status: model.DiagnosisReportSucceeded, Message: "采样完成",
		ActualRuntimeMs: 30120, UnloadConfirmed: true,
		Evidence: json.RawMessage(`{"top_stacks":[{"stack":"a;b","count":10}]}`),
		Artifact: ArtifactRef{ArtifactID: artifact.ID, SHA256: "abc123"},
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	final, err := svc.Get(ctx, admin, view.ID)
	if err != nil || final.Status != model.DiagnosisTaskSucceeded {
		t.Fatalf("final = %+v err=%v", final, err)
	}
	if final.ActualRuntimeMs != 30120 || !final.UnloadConfirmed {
		t.Fatalf("runtime/unload = %d/%v", final.ActualRuntimeMs, final.UnloadConfirmed)
	}
	var evidence map[string]any
	if err := json.Unmarshal(final.Evidence, &evidence); err != nil {
		t.Fatalf("evidence = %s", string(final.Evidence))
	}
	if _, ok := evidence["top_stacks"]; !ok {
		t.Fatalf("evidence missing top_stacks: %s", string(final.Evidence))
	}
	if final.Artifact == nil || final.Artifact.ArtifactID != artifact.ID ||
		final.Artifact.SHA256 != "abc123" || final.Artifact.TTLHours != 72 {
		t.Fatalf("artifact ref = %+v", final.Artifact)
	}
	if final.Artifact.DownloadPath == "" {
		t.Fatal("artifact download path empty")
	}
}

func TestReportValidation(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile, Approved: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Pull(ctx, agent.ID, 5); err != nil {
		t.Fatal(err)
	}
	// 内联证据超上限：拒绝并要求走制品通道（不受 stdout 截断影响的正路）。
	big := make([]byte, 5<<10)
	for i := range big {
		big[i] = 'a'
	}
	if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
		Status: model.DiagnosisReportSucceeded, Evidence: json.RawMessage(big),
	}); err == nil {
		t.Fatal("oversized inline evidence accepted")
	}
	// 火焰图模板必须带制品引用。
	if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
		Status: model.DiagnosisReportSucceeded,
	}); err == nil {
		t.Fatal("artifact-less report accepted for cpu_profile")
	}
	// 哈希不一致拒绝。
	artifact := &model.Artifact{Filename: "cpu.svg", SHA256: "real", Size: 1,
		StoragePath: "/tmp/x", CreatedAt: time.Now().UTC()}
	if err := dao.NewArtifactRepository().Create(ctx, artifact); err != nil {
		t.Fatal(err)
	}
	if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
		Status:   model.DiagnosisReportSucceeded,
		Artifact: ArtifactRef{ArtifactID: artifact.ID, SHA256: "forged"},
	}); err == nil {
		t.Fatal("sha mismatch accepted")
	}
}

func TestCancelAndUnloadConfirmation(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateSchedOffCPU, Approved: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Pull(ctx, agent.ID, 5); err != nil {
		t.Fatal(err)
	}
	canceled, err := svc.Cancel(ctx, admin, view.ID)
	if err != nil || canceled.Status != model.DiagnosisTaskCanceled {
		t.Fatalf("cancel = %+v err=%v", canceled, err)
	}
	// 下次拉取必须收到卸载指令；探针不卸载就没有「无限运行的探针」。
	pulled, err := svc.Pull(ctx, agent.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(pulled.Unloads) != 1 || pulled.Unloads[0].TaskID != view.ID ||
		pulled.Unloads[0].Reason != "canceled" {
		t.Fatalf("unloads = %+v", pulled.Unloads)
	}
	// 卸载确认幂等可重复。
	for i := 0; i < 2; i++ {
		if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
			Status: model.DiagnosisReportProbeUnload, Message: "probe unloaded",
		}); err != nil {
			t.Fatalf("probe_unload #%d: %v", i, err)
		}
	}
	final, err := svc.Get(ctx, admin, view.ID)
	if err != nil || !final.UnloadConfirmed || final.UnloadedAt == nil {
		t.Fatalf("final = %+v err=%v", final, err)
	}
}

func TestLeaseExpiryReconcileToFailed(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateBlockIOSlow,
		DurationSec: 1, Approved: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Pull(ctx, agent.ID, 5); err != nil {
		t.Fatal(err)
	}
	// 宽限 1s + duration 1s：等待过期后收割。
	time.Sleep(2100 * time.Millisecond)
	svc.ReapNow(ctx)
	expired, err := svc.Get(ctx, admin, view.ID)
	if err != nil || expired.Status != model.DiagnosisTaskUnknown {
		t.Fatalf("expired = %+v err=%v", expired, err)
	}
	// 重连对账：卸载指令（reason=lease_expired）+ probe_unload ⇒ failed
	// （探针已停、证据丢失，不臆造成功）。
	pulled, err := svc.Pull(ctx, agent.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(pulled.Unloads) != 1 || pulled.Unloads[0].Reason != "lease_expired" {
		t.Fatalf("unloads = %+v", pulled.Unloads)
	}
	if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
		Status: model.DiagnosisReportProbeUnload}); err != nil {
		t.Fatal(err)
	}
	final, err := svc.Get(ctx, admin, view.ID)
	if err != nil || final.Status != model.DiagnosisTaskFailed || !final.UnloadConfirmed {
		t.Fatalf("final = %+v err=%v", final, err)
	}
}

func TestLateReportConvergesUnknown(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateSchedOffCPU, Approved: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Pull(ctx, agent.ID, 5); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2100 * time.Millisecond)
	svc.ReapNow(ctx)
	// 迟到回传把 unknown 收敛为真实终态（回执不丢）。
	if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
		Status: model.DiagnosisReportSucceeded, Message: "迟到回执",
		ActualRuntimeMs: 600, Evidence: json.RawMessage(`{"summary":"ok"}`),
	}); err != nil {
		t.Fatalf("late report: %v", err)
	}
	final, err := svc.Get(ctx, admin, view.ID)
	if err != nil || final.Status != model.DiagnosisTaskSucceeded {
		t.Fatalf("final = %+v err=%v", final, err)
	}
}

func TestUnifiedQueryAndReconciler(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile,
		DurationSec: 1, Approved: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 统一任务视图并入（issue #3 + #9 验收第 5 条）。
	query := task.NewService()
	items, err := query.List(ctx, admin, task.Filter{Domain: task.DomainDiagnosis})
	if err != nil || len(items) != 1 {
		t.Fatalf("unified list = %+v err=%v", items, err)
	}
	if items[0].Domain != task.DomainDiagnosis || items[0].TaskID != view.ID ||
		items[0].State != task.StatePending {
		t.Fatalf("item = %+v", items[0])
	}
	got, err := query.Get(ctx, admin, task.DomainDiagnosis, view.ID)
	if err != nil || got.TaskID != view.ID {
		t.Fatalf("unified get = %+v err=%v", got, err)
	}
	// 全域合并查询也能带出诊断任务。
	all, err := query.List(ctx, admin, task.Filter{})
	if err != nil || len(all) != 1 {
		t.Fatalf("all list = %+v err=%v", all, err)
	}

	// 统一对账框架的 diagnosis 域实现。
	task.RegisterReconciler(task.DomainDiagnosis, svc)
	defer func() { task.RegisterReconciler(task.DomainDiagnosis, nil) }()
	node, err := task.Reconcile(ctx, *items[0])
	if err != nil || node.State != task.StateUnknown {
		t.Fatalf("reconcile = %+v err=%v", node, err)
	}
	// 显式对账入口：pending 无需对账（无副作用争议），原样返回。
	reconciled, err := svc.Reconcile(ctx, admin, view.ID)
	if err != nil || reconciled.Status != model.DiagnosisTaskPending {
		t.Fatalf("reconciled = %+v err=%v", reconciled, err)
	}
	// 领取后失联（租约超时）落 unknown，显式对账维持 unknown（节点查询
	// 未接入时不臆造终态）。duration=1s + 宽限 1s 保证 2s 后可收割。
	if _, err := svc.Pull(ctx, agent.ID, 5); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2100 * time.Millisecond)
	svc.ReapNow(ctx)
	reconciled, err = svc.Reconcile(ctx, admin, view.ID)
	if err != nil || reconciled.Status != model.DiagnosisTaskUnknown {
		t.Fatalf("reconciled unknown = %+v err=%v", reconciled, err)
	}
}

func TestTemplatesWhitelistShape(t *testing.T) {
	list := Templates()
	if len(list) != 4 {
		t.Fatalf("templates = %d", len(list))
	}
	names := map[string]bool{}
	for _, tpl := range list {
		names[tpl.Name] = true
		if tpl.RiskLevel == "" || tpl.RequiredCapability == "" {
			t.Fatalf("template %s missing risk/capability", tpl.Name)
		}
	}
	for _, want := range []string{"cpu_profile", "sched_offcpu", "blockio_slow", "net_path"} {
		if !names[want] {
			t.Fatalf("template %s missing", want)
		}
	}
}

// TestRequiredCapabilityNodeRejectEndToEnd manage-service#41 判据2 的
// 端到端用例：控制面下发带 required_capability 的诊断任务 → 节点侧前置
// 校验拒收（fake node report：reason=unsupported capability=<name>，
// 与 manage-agent diagnosis_capability.go 回执同构）→ 状态与原因经
// Get（GET /api/v1/diagnosis-tasks/:id 的 service 面）可查。
func TestRequiredCapabilityNodeRejectEndToEnd(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()

	// 1) 控制面下发：模板白名单自带 required_capability（net_path → ebpf.net）；
	//    高危模板走一次性审批凭证（manage-service#48 载体）。
	grant, gerr := svc.GrantApproval(ctx, admin, project.ID, GrantInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{"iface":"eth0"}`),
	})
	if gerr != nil {
		t.Fatalf("grant approval: %v", gerr)
	}
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{"iface":"eth0"}`),
		ApprovalToken: grant.Token,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.RequiredCapability != "ebpf.net" || view.Status != model.DiagnosisTaskPending {
		t.Fatalf("create view = %+v", view)
	}

	// 2) 节点拉取：AgentTask 透传 required_capability（下发链路闭环）。
	pulled, err := svc.Pull(ctx, agent.ID, 5)
	if err != nil || len(pulled.List) != 1 {
		t.Fatalf("pull = %+v err=%v", pulled, err)
	}
	agentTask := pulled.List[0]
	if agentTask.TaskID != view.ID || agentTask.RequiredCapability != "ebpf.net" {
		t.Fatalf("agent task = %+v", agentTask)
	}

	// 3) 节点拒收回执（fake executor 前置校验：能力未声明 → unsupported）。
	if err := svc.Report(ctx, agent.ID, view.ID, ReportInput{
		Status:          model.DiagnosisReportFailed,
		Message:         "unsupported capability=ebpf.net: not declared by local capability source (manifest)",
		UnloadConfirmed: true,
	}); err != nil {
		t.Fatalf("node reject report: %v", err)
	}

	// 4) 状态可查：failed + 结构化原因原样落库（GET /diagnosis-tasks/:id）。
	got, err := svc.Get(ctx, admin, view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != model.DiagnosisTaskFailed {
		t.Fatalf("status = %q, want failed", got.Status)
	}
	if !strings.HasPrefix(got.Message, "unsupported capability=ebpf.net") {
		t.Fatalf("message = %q, want reason=unsupported capability=<name>", got.Message)
	}
	if got.RequiredCapability != "ebpf.net" || !got.UnloadConfirmed || got.FinishedAt == nil {
		t.Fatalf("view = %+v（能力/卸载/终态时刻应齐）", got)
	}

	// 列表按状态过滤同样可查（控制台「失败任务」视图的取数路径）。
	views, total, _, _, err := svc.List(ctx, admin, project.ID, 1, 20,
		model.DiagnosisTaskFailed, "", 0)
	if err != nil || total != 1 || len(views) != 1 || views[0].ID != view.ID {
		t.Fatalf("list failed tasks = %d/%d err=%v", len(views), total, err)
	}
}

// TestCapabilityGate issue #74 期望 2 的控制面端到端：创建时按节点插件清单
// 做能力门禁（近似语义——逐探针能力名只在节点本地 sensor 清单，控制面以
// 「插件清单是否含 ebpf_sensor」收敛三态）。
//   - 清单有插件但无 ebpf_sensor → 409 拒绝，错误可读（不再制造永远
//     pending 的任务），拒绝留痕审计；
//   - 清单含 ebpf_sensor → 放行，capability_state=reported；
//   - 无清单（老版本 agent）→ 放行，capability_state=unknown（视图标注）。
func TestCapabilityGate(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()

	installPlugins := func(names ...string) {
		plugins := make([]model.InstancePlugin, 0, len(names))
		for _, name := range names {
			plugins = append(plugins, model.InstancePlugin{AgentID: agent.ID, Name: name,
				CapabilitiesJSON: `{"name":"linux.ebpf.sensor","risk_level":"high"}`,
				CollectedAt:      now})
		}
		if err := dao.NewInventoryRepository().ReplacePlugins(ctx, agent.ID, plugins); err != nil {
			t.Fatalf("replace plugins: %v", err)
		}
	}

	// 1) 无清单（老版本 agent）：能力未知 → 放行 + unknown 标注（Get 可查）。
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile, Approved: true,
	})
	if err != nil {
		t.Fatalf("create without inventory should pass as unknown: %v", err)
	}
	if view.CapabilityState != model.DiagnosisCapabilityUnknown {
		t.Fatalf("capability_state = %q, want unknown", view.CapabilityState)
	}

	// 2) 清单有插件但不含 ebpf_sensor（如只装了 os_monitor）→ 409 拒绝。
	installPlugins("os_monitor", "sysinfo_collector")
	rejected, rerr := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile, Approved: true,
	})
	if rejected != nil || rerr == nil {
		t.Fatalf("create without ebpf_sensor should be rejected, got %v/%v", rejected, rerr)
	}
	if !strings.Contains(rerr.Error(), "节点不支持模板 cpu_profile") ||
		!strings.Contains(rerr.Error(), "ebpf.oncpu") {
		t.Fatalf("reject message not readable: %v", rerr)
	}
	// 拒绝留痕（验收第 3 条口径：拒绝也要审计）。
	if auditCount(t, ctx, "") < 2 {
		t.Fatal("capability rejection audit entry missing")
	}
	// 高危模板的凭证签发走同一校验：能力不足在签发处即被拒（不烧凭证预算）。
	if _, gerr := svc.GrantApproval(ctx, admin, project.ID, GrantInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{"iface":"eth0"}`),
	}); gerr == nil || !strings.Contains(gerr.Error(), "节点不支持模板") {
		t.Fatalf("grant without ebpf_sensor should be rejected, got %v", gerr)
	}

	// 3) 清单含 ebpf_sensor → 放行，capability_state=reported（近似结论随行落库）。
	installPlugins("os_monitor", "ebpf_sensor")
	view, err = svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile, Approved: true,
	})
	if err != nil {
		t.Fatalf("create with ebpf_sensor: %v", err)
	}
	if view.CapabilityState != model.DiagnosisCapabilityReported {
		t.Fatalf("capability_state = %q, want reported", view.CapabilityState)
	}
	got, err := svc.Get(ctx, admin, view.ID)
	if err != nil || got.CapabilityState != model.DiagnosisCapabilityReported {
		t.Fatalf("get capability_state = %+v err=%v", got, err)
	}
}

// TestUnclaimedPendingTimeout issue #74 期望 3：pending 超过未领取窗口后由
// reaper 收场为 failed + 可读原因（探针从未挂载，无副作用），用户不再无限
// 等待。默认窗口 conf.Diagnosis.PendingTTLMinutes（缺省 60，setup 注入 1），
// bootstrap.go 的 DiagnosisReaper 循环默认启用。
func TestUnclaimedPendingTimeout(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	view, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateCPUProfile, Approved: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 回溯 created_at 越过未领取窗口（1 分钟），避免真实等待。
	if err := db.GetDB().Model(&model.DiagnosisTask{}).
		Where("id = ?", view.ID).
		Update("created_at", time.Now().UTC().Add(-2*time.Minute)).Error; err != nil {
		t.Fatalf("backdate created_at: %v", err)
	}
	svc.ReapNow(ctx)
	expired, err := svc.Get(ctx, admin, view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if expired.Status != model.DiagnosisTaskFailed {
		t.Fatalf("status = %q, want failed", expired.Status)
	}
	if !strings.Contains(expired.Message, "未在超时内领取") {
		t.Fatalf("message = %q, want 未领取原因", expired.Message)
	}
	if expired.FinishedAt == nil {
		t.Fatal("finished_at missing on reaped task")
	}
	// 未领取的任务不该出现在节点拉取队列（已终态）。
	pulled, err := svc.Pull(ctx, agent.ID, 5)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if len(pulled.List) != 0 {
		t.Fatalf("reaped task should not be pulled, got %+v", pulled.List)
	}
}

// gatherMetricValue 从 ekitmetrics.Registry 抓取命名指标（按 label 过滤），
// 返回 gauge/counter 值——判据 3「覆盖率度量可出报告」的读取面与 Prometheus
// /metrics 抓取同源。
func gatherMetricValue(t *testing.T, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	families, err := ekitmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			match := true
			for _, lp := range m.GetLabel() {
				want, ok := labels[lp.GetName()]
				if !ok || want != lp.GetValue() {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			if g := m.GetGauge(); g != nil {
				return g.GetValue(), true
			}
			if c := m.GetCounter(); c != nil {
				return c.GetValue(), true
			}
		}
	}
	return 0, false
}

// TestApprovalCredentialOneTimeAndParamsBinding manage-service#48 判据 1/2/3
// 的控制面端到端：
//   - 判据 1：凭证被用于不同参数时拒绝执行（params_mismatch，且不烧凭证）；
//   - 判据 2：同一凭证二次使用被拒（consumed）；
//   - 判据 3：审批覆盖率度量可出报告（granted/consumed/rejected/expired
//     计数 + approval_coverage_ratio 仪表，门槛 100%）。
func TestApprovalCredentialOneTimeAndParamsBinding(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	paramsA := json.RawMessage(`{"iface":"eth0"}`)
	paramsB := json.RawMessage(`{"iface":"eth1"}`)
	create := func(params json.RawMessage, token string) (*View, error) {
		return svc.Create(ctx, admin, project.ID, CreateInput{
			AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
			DurationSec: 60, Params: params, ApprovalToken: token,
		})
	}

	// 签发：绑定 (diagnosis.create, 项目/节点/模板, 执行参数哈希, 过期)。
	grant, err := svc.GrantApproval(ctx, admin, project.ID, GrantInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: paramsA,
	})
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if grant.Action != approval.ActionDiagnosisCreate || grant.ParamsHash == "" ||
		!grant.ExpiresAt.After(time.Now()) {
		t.Fatalf("grant = %+v", grant)
	}
	if grant.RiskLevel != model.DiagnosisRiskHigh {
		t.Fatalf("grant risk = %q", grant.RiskLevel)
	}

	// 判据 1：换参数执行 → 拒绝，且拒绝不消费凭证。
	if _, err := create(paramsB, grant.Token); err == nil ||
		!strings.Contains(err.Error(), "params_mismatch") {
		t.Fatalf("different params should be rejected, got %v", err)
	}

	// 同参数执行 → 成功（凭证即审批，取代布尔位）。
	view, err := create(paramsA, grant.Token)
	if err != nil {
		t.Fatalf("create with credential: %v", err)
	}
	if view.Status != model.DiagnosisTaskPending {
		t.Fatalf("view = %+v", view)
	}
	// 审批人回链到凭证签发人（与执行人解耦的审计口径）。
	if view.ApprovedByName != "root" {
		t.Fatalf("approved_by = %q, want granter", view.ApprovedByName)
	}

	// 判据 2：同一凭证二次使用 → 拒绝（consumed）。
	if _, err := create(paramsA, grant.Token); err == nil ||
		!strings.Contains(err.Error(), "consumed") {
		t.Fatalf("replay should be rejected, got %v", err)
	}

	// 高危布尔位无效：必须走凭证。
	if _, err := svc.Create(ctx, admin, project.ID, CreateInput{
		AgentID: agent.ID, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: paramsA, Approved: true,
	}); err == nil || !strings.Contains(err.Error(), "approval credential") {
		t.Fatalf("high-risk boolean approval should be rejected, got %v", err)
	}

	// 判据 3：覆盖率度量可出报告——高危执行 1 次、经凭证 1 次 ⇒ 100%。
	ratio, ok := gatherMetricValue(t, "approval_coverage_ratio", map[string]string{
		"action": approval.ActionDiagnosisCreate, "risk": "high",
	})
	if !ok || ratio != 1 {
		t.Fatalf("approval_coverage_ratio = %v found=%v, want 1", ratio, ok)
	}
	if granted, ok := gatherMetricValue(t, "approval_credential_granted_total",
		map[string]string{"action": approval.ActionDiagnosisCreate}); !ok || granted < 1 {
		t.Fatalf("granted counter = %v found=%v", granted, ok)
	}
	if consumed, ok := gatherMetricValue(t, "approval_credential_consumed_total",
		map[string]string{"action": approval.ActionDiagnosisCreate}); !ok || consumed < 1 {
		t.Fatalf("consumed counter = %v found=%v", consumed, ok)
	}
	// 被拒的布尔尝试与换参数尝试都进 rejected（reason 分桶可定位）。
	if rejected, ok := gatherMetricValue(t, "approval_credential_rejected_total",
		map[string]string{"action": approval.ActionDiagnosisCreate,
			"reason": approval.ReasonMissing}); !ok || rejected < 1 {
		t.Fatalf("rejected(missing) counter = %v found=%v", rejected, ok)
	}
	if rejected, ok := gatherMetricValue(t, "approval_credential_rejected_total",
		map[string]string{"action": approval.ActionDiagnosisCreate,
			"reason": approval.ReasonParamsMismatch}); !ok || rejected < 1 {
		t.Fatalf("rejected(params_mismatch) counter = %v found=%v", rejected, ok)
	}

	// 审计：签发留痕（diagnosis.approve 语义 + 高危动作可枚举）。
	var approvals int64
	if err := db.GetDB().Model(&model.AuditLog{}).
		Where("semantic_action = ?", model.SemanticDiagnosisApprove).
		Count(&approvals).Error; err != nil {
		t.Fatalf("count approval audits: %v", err)
	}
	if approvals == 0 {
		t.Fatal("grant audit entry missing")
	}
}

// TestPullLegacyEmptyParamsDoesNotPanic 43 环境回归（2026-12-15）：
// 存量任务行 params_json 为空串时，Pull 返回的 json.RawMessage("") 在序列化
// 响应时 panic（"unexpected end of JSON input" → 500），agent 反复拉取失败、
// 任务租约到期 failed。Pull / toView 必须把空/非法 JSON 收敛为 null。
func TestPullLegacyEmptyParamsDoesNotPanic(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	row := &model.DiagnosisTask{
		ProjectID: project.ID, AgentID: agent.ID, ResourceID: agent.AgentUUID,
		Template: model.DiagnosisTemplateCPUProfile, Status: model.DiagnosisTaskPending,
		ParamsJSON: "", ResultJSON: "", DurationSec: 30, AttemptID: 1,
		RiskLevel: model.DiagnosisRiskLow, Summary: "legacy row",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.GetDB().Create(row).Error; err != nil {
		t.Fatalf("seed legacy task: %v", err)
	}
	pulled, err := svc.Pull(ctx, agent.ID, 5)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	b, err := json.Marshal(pulled)
	if err != nil {
		t.Fatalf("marshal pull result: %v", err)
	}
	if !strings.Contains(string(b), "task_id") {
		t.Fatalf("unexpected pull payload: %s", b)
	}
	view, err := svc.Get(ctx, admin, row.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.Evidence != nil && !json.Valid(view.Evidence) {
		t.Fatalf("invalid evidence JSON: %q", view.Evidence)
	}
	if _, err := json.Marshal(view); err != nil {
		t.Fatalf("marshal view: %v", err)
	}
}
