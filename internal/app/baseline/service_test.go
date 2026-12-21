package baseline

import (
	"context"
	"testing"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newBaselineTestEnv 起 sqlite 内存库，返回基线服务与测试操作者
// （基线域无外呼，不需假服务器；ops 传 nil 走自建实例测试形态）。
func newBaselineTestEnv(t *testing.T) (*Service, *model.User, uint64) {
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
		Baseline: conf.BaselineConfig{ScanEnabled: true},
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
	projectSvc := project.NewService()
	proj, err := projectSvc.Create(ctx, admin, "基线测试项目", "baseline-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	svc := NewService(nil)
	return svc, admin, proj.ID
}

func seedBaselineAgent(t *testing.T, svc *Service, projectID uint64, uuid string) uint64 {
	t.Helper()
	ctx := context.Background()
	agent := &model.Agent{AgentUUID: uuid, ProjectID: projectID,
		Hostname: uuid + "-host", OSFamily: "centos", OSVersionID: "9",
		Status: model.AgentStatusAllowed}
	if err := svc.agents.Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return agent.ID
}

func oscapFinding(id string) plugindata.BaselinePluginFinding {
	return plugindata.BaselinePluginFinding{
		BaselineID: id, Title: "Rule " + id, Severity: "medium",
		Engine: "oscap", Remediation: "fix " + id,
	}
}

func lynisFinding(id string) plugindata.BaselinePluginFinding {
	return plugindata.BaselinePluginFinding{
		BaselineID: id, Title: "Suggestion " + id, Severity: "HIGH",
		Engine: "lynis", Category: "AUTH",
	}
}

// 插件发现入库：全量对账（首轮新增 / 二轮缺席 resolved）+ 引擎范围隔离
// （oscap 批次不动 lynis 发现）+ 空批次语义。
func TestIngestBaselineFindings(t *testing.T) {
	svc, _, projectID := newBaselineTestEnv(t)
	agentID := seedBaselineAgent(t, svc, projectID, "baseline-agent-1")
	ctx := context.Background()

	// 首轮：oscap 两条 + lynis 一条。
	batch := []plugindata.BaselinePluginFinding{
		oscapFinding("rule_aaa"), oscapFinding("rule_bbb"), lynisFinding("AUTH-9283"),
	}
	n, err := svc.IngestPluginFindings(ctx, agentID, map[string]string{"engine": "oscap"}, batch)
	if err != nil || n != 3 {
		t.Fatalf("first ingest = %d (err %v), want 3", n, err)
	}
	rows, err := svc.baselines.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %d (err %v), want 3", len(rows), err)
	}
	if rows[0].Source != "plugin-baseline" {
		t.Fatalf("row = %+v", rows[0])
	}

	// 二轮 oscap 只报 rule_aaa：rule_bbb 对账 resolved，lynis 不动。
	if _, err := svc.IngestPluginFindings(ctx, agentID, map[string]string{"engine": "oscap"},
		[]plugindata.BaselinePluginFinding{oscapFinding("rule_aaa")}); err != nil {
		t.Fatalf("second ingest: %v", err)
	}
	open, err := svc.baselines.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(open) != 2 {
		t.Fatalf("open after reconcile = %d (err %v), want 2 (rule_aaa + lynis)", len(open), err)
	}
	for _, row := range open {
		if row.BaselineID == "rule_bbb" {
			t.Fatalf("rule_bbb should be resolved, got %+v", row)
		}
	}

	// 空批次 + attr.engine=oscap：oscap 全量清白（rule_aaa resolved），lynis 保持。
	if _, err := svc.IngestPluginFindings(ctx, agentID, map[string]string{"engine": "oscap"},
		nil); err != nil {
		t.Fatalf("empty batch ingest: %v", err)
	}
	open, err = svc.baselines.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(open) != 1 || open[0].Engine != "lynis" {
		t.Fatalf("open after clean oscap batch = %v (err %v), want lynis only", open, err)
	}

	// 空批次且无引擎归属：保守跳过对账（lynis 发现不被误清空）。
	if _, err := svc.IngestPluginFindings(ctx, agentID, map[string]string{}, nil); err != nil {
		t.Fatalf("no-engine empty batch: %v", err)
	}
	open, err = svc.baselines.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(open) != 1 {
		t.Fatalf("open must be untouched, got %d (err %v)", len(open), err)
	}

	// 未知 agent 拒绝。
	if _, err := svc.IngestPluginFindings(ctx, 99999, map[string]string{"engine": "oscap"},
		[]plugindata.BaselinePluginFinding{oscapFinding("x")}); err == nil {
		t.Fatal("unknown agent must be rejected")
	}

	// 跨 agent 的 finding key 隔离。
	agent2 := seedBaselineAgent(t, svc, projectID, "baseline-agent-2")
	if _, err := svc.IngestPluginFindings(ctx, agent2, map[string]string{"engine": "lynis"},
		[]plugindata.BaselinePluginFinding{lynisFinding("SHLL-6220")}); err != nil {
		t.Fatalf("agent2 ingest: %v", err)
	}
	rows2, _ := svc.baselines.ListForAgent(ctx, agent2, true, 0)
	if len(rows2) != 1 || rows2[0].BaselineID != "SHLL-6220" {
		t.Fatalf("agent2 rows = %+v", rows2)
	}
	// agent1 的发现不受 agent2 影响且空 lynis 批次清掉 agent2 的 lynis 发现。
	if _, err := svc.IngestPluginFindings(ctx, agent2, map[string]string{"engine": "lynis"},
		nil); err != nil {
		t.Fatalf("agent2 clean batch: %v", err)
	}
	rows2, _ = svc.baselines.ListForAgent(ctx, agent2, true, 0)
	if len(rows2) != 0 {
		t.Fatalf("agent2 clean = %+v, want empty", rows2)
	}
}

// 开关门控：关闭时手动触发被拒（列表/统计不受影响由 handler 层保证，
// 服务层只验证 TriggerScan 的门）。
func TestTriggerScanGated(t *testing.T) {
	svc, admin, projectID := newBaselineTestEnv(t)
	ctx := context.Background()
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("enabled trigger should pass (dispatch may fail on empty agents): %v", err)
	}
	conf.GlobalConfig.Baseline.ScanEnabled = false
	if _, err := svc.TriggerScan(ctx, admin, projectID); err == nil {
		t.Fatal("disabled trigger must be rejected")
	}
}

// TestListFindingsNormalizesPagingAndSeverityOrder 回归：page/pageSize 归一
// （返回体与查询一致）；severity 大小写归一；排序按严重度语义（HIGH →
// MEDIUM → LOW）而不是字符串字典序。
func TestListFindingsNormalizesPagingAndSeverityOrder(t *testing.T) {
	svc, admin, projectID := newBaselineTestEnv(t)
	agentID := seedBaselineAgent(t, svc, projectID, "baseline-order-agent")
	ctx := context.Background()
	batch := []plugindata.BaselinePluginFinding{
		{BaselineID: "b-low", Title: "low", Severity: "low", Engine: "oscap"},
		{BaselineID: "b-high", Title: "high", Severity: "high", Engine: "oscap"},
		{BaselineID: "b-med", Title: "med", Severity: "moderate", Engine: "oscap"},
	}
	if _, err := svc.IngestPluginFindings(ctx, agentID, map[string]string{"engine": "oscap"}, batch); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	rows, total, page, pageSize, err := svc.ListFindings(ctx, admin, projectID, "", "", "", 0, "", 0, 500)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if page != 1 || pageSize != 200 {
		t.Fatalf("paging = %d/%d, want 1/200", page, pageSize)
	}
	if total != 3 || len(rows) != 3 {
		t.Fatalf("total/rows = %d/%d, want 3/3", total, len(rows))
	}
	if rows[0].Severity != "HIGH" || rows[1].Severity != "MEDIUM" || rows[2].Severity != "LOW" {
		t.Fatalf("severity order/normalization = %q,%q,%q", rows[0].Severity, rows[1].Severity, rows[2].Severity)
	}
}
