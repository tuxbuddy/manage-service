package vuln

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newVulnTestEnv 起 sqlite 内存库 + 假 OSV 服务，返回扫描服务与测试操作者。
// conf 在 NewService 之前落位（OSV 客户端按构造时配置固化）。
func newVulnTestEnv(t *testing.T, handler http.HandlerFunc) (*Service, *model.User, uint64, *int) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	requests := 0
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{
			JWTSecret:            "unit-test-secret",
			TokenTTLHours:        1,
			AdminInitialPassword: "admin-test-pass",
		},
		Vuln: conf.VulnConfig{
			ScanEnabled: true, OSVAPIURL: srv.URL + "/v1",
			// OCSA 源与 OSV 共用同一假服务器（/v1 路径前缀区分路由）；
			// 客户端按构造时配置固化，必须在 NewService 之前落位。
			OcsaAPIURL:        srv.URL + "/v1",
			RequestTimeoutSec: 5, QueryBatchSize: 100,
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
	projectSvc := project.NewService()
	proj, err := projectSvc.Create(ctx, admin, "漏洞测试项目", "vuln-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	// ops 传 nil：NewService 回退自建实例（测试形态），复用本用例内存库。
	svc := NewService(nil)
	return svc, admin, proj.ID, &requests
}

// seedAgent 写入节点与其包清单；包行的 AgentID 由 helper 盖章（调用方无需预知）。
func seedAgent(t *testing.T, svc *Service, projectID uint64, family, version string,
	packages []model.InstancePackage,
) uint64 {
	t.Helper()
	ctx := context.Background()
	agent := &model.Agent{AgentUUID: "vuln-agent-" + family + "-" + version, ProjectID: projectID,
		Hostname: family + "-host", OSFamily: family, OSVersionID: version,
		Status: model.AgentStatusAllowed}
	if err := svc.agents.Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	for i := range packages {
		packages[i].AgentID = agent.ID
	}
	if err := svc.inventory.Replace(ctx, agent.ID, packages, nil, nil, nil); err != nil {
		t.Fatalf("seed inventory: %v", err)
	}
	return agent.ID
}

// waitRunFinished 轮询任务终态（扫描在后台 goroutine 跑）。
func waitRunFinished(t *testing.T, svc *Service, projectID uint64) *model.VulnScanRun {
	t.Helper()
	for i := 0; i < 200; i++ {
		run, err := svc.vulns.LastRun(context.Background(), projectID)
		if err == nil && run != nil && run.Status != model.VulnScanRunning {
			return run
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("scan did not finish in time")
	return nil
}

// 扫描对账全流程：首轮全 open → 复刷 last_seen → 包升级后复扫 resolved。
func TestScanReconcilesFindings(t *testing.T) {
	osvHit := func(fixed string) []*osvVuln {
		return []*osvVuln{{
			ID: "GHSA-test-1", Aliases: []string{"CVE-2026-9999"},
			Summary:          "test vulnerability",
			DatabaseSpecific: map[string]any{"severity": "high"},
			Affected: []osvAffected{{
				Package: osvPackage{Name: "curl", Ecosystem: "Ubuntu:24.04"},
				Ranges:  []osvRange{{Events: []map[string]any{{"fixed": fixed}}}},
			}},
		}}
	}
	svc, admin, projectID, _ := newVulnTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Queries []osvQuery `json:"queries"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		results := make([][]*osvVuln, 0, len(body.Queries))
		for _, q := range body.Queries {
			// 模拟 OSV 的区间判定：修复版本（含）之后不再命中。
			if q.Package.Name == "curl" && q.Version != "8.5.0-2ubuntu10.4" {
				results = append(results, osvHit("8.5.0-2ubuntu10.4"))
			} else {
				results = append(results, nil)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	})
	ctx := context.Background()

	agentID := seedAgent(t, svc, projectID, "ubuntu", "24.04", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "2ubuntu10.1", Arch: "amd64", Source: "deb"},
		{Name: "bash", Version: "5.2", Release: "21", Arch: "amd64", Source: "deb"},
		{Name: "kernel-meta", Version: "6.8", Release: "1", Arch: "x86_64", Source: "rpm"},
	})

	run, err := svc.TriggerScan(ctx, admin, projectID)
	if err != nil {
		t.Fatalf("trigger scan: %v", err)
	}
	if run.Status != model.VulnScanRunning {
		t.Fatalf("run status = %q, want running", run.Status)
	}
	run = waitRunFinished(t, svc, projectID)
	if run.Status != model.VulnScanSuccess || run.AgentsScanned != 1 {
		t.Fatalf("run = %+v", run)
	}
	if run.FindingsNew != 1 || run.FindingsResolved != 0 {
		t.Fatalf("first scan counts: new=%d resolved=%d, want 1/0", run.FindingsNew, run.FindingsResolved)
	}
	findings, err := svc.vulns.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %v (err %v), want 1 open", findings, err)
	}
	row := findings[0]
	if row.CVEID != "CVE-2026-9999" || row.Severity != "HIGH" || row.FixedVersion != "8.5.0-2ubuntu10.4" {
		t.Fatalf("finding row = %+v", row)
	}
	if row.Ecosystem != "Ubuntu:24.04" || row.InstalledVersion != "8.5.0-2ubuntu10.1" {
		t.Fatalf("finding identity = %s/%s", row.Ecosystem, row.InstalledVersion)
	}

	// 复扫同样数据：仍在 → updated，不产生新行。
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("retrigger: %v", err)
	}
	run = waitRunFinished(t, svc, projectID)
	if run.FindingsNew != 0 || run.FindingsUpdated != 1 {
		t.Fatalf("second scan counts: new=%d updated=%d", run.FindingsNew, run.FindingsUpdated)
	}

	// 升级 curl 到修复版本后复扫：该发现 resolved。
	pkgs := []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "2ubuntu10.4", Arch: "amd64", Source: "deb"},
		{Name: "bash", Version: "5.2", Release: "21", Arch: "amd64", Source: "deb"},
	}
	for i := range pkgs {
		pkgs[i].AgentID = agentID
	}
	if err := svc.inventory.Replace(ctx, agentID, pkgs, nil, nil, nil); err != nil {
		t.Fatalf("upgrade inventory: %v", err)
	}
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("trigger after upgrade: %v", err)
	}
	run = waitRunFinished(t, svc, projectID)
	if run.FindingsResolved != 1 {
		t.Fatalf("resolved = %d, want 1", run.FindingsResolved)
	}
	remaining, err := svc.vulns.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("open findings after fix = %v (err %v), want 0", remaining, err)
	}
}

// 无数据源的节点（opencloudos）显式 skipped，不是静默漏扫；清单为空的
// 节点不做对账（防上报失败误报 resolved）；两者都不触发 OSV 调用。
func TestScanSkipsAndEmptyInventory(t *testing.T) {
	svc, admin, projectID, requests := newVulnTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Queries []osvQuery `json:"queries"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(map[string]any{"results": make([][]*osvVuln, len(body.Queries))})
	})

	seedAgent(t, svc, projectID, "opencloudos", "9.6", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "1.oc9", Arch: "x86_64", Source: "rpm"},
	})
	seedAgent(t, svc, projectID, "ubuntu", "24.04", nil)

	if _, err := svc.TriggerScan(context.Background(), admin, projectID); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	run := waitRunFinished(t, svc, projectID)
	if run.Status != model.VulnScanSuccess || run.AgentsScanned != 0 || run.AgentsTotal != 2 {
		t.Fatalf("run = %+v", run)
	}
	if run.Message == "" || !contains(run.Message, "no source for opencloudos/9.6") {
		t.Fatalf("skip reason missing in message: %q", run.Message)
	}
	if !contains(run.Message, "empty inventory") {
		t.Fatalf("empty inventory reason missing: %q", run.Message)
	}
	if *requests != 0 {
		t.Fatalf("OSV called %d times, want 0 (all nodes skipped)", *requests)
	}
}

// 开关默认关：TriggerScan 被拒、OSV 零调用；列表/统计 API 不受开关影响。
func TestScanDisabledByDefault(t *testing.T) {
	svc, admin, projectID, requests := newVulnTestEnv(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("OSV must not be called when scanning is disabled")
	})
	ctx := context.Background()

	// env 助手默认开扫描（供其它用例）；本用例显式落回缺省关闭态，
	// 验证关闭语义：拒绝触发、零外呼、只读面不受影响。
	conf.GlobalConfig.Vuln.ScanEnabled = false
	if svc.ScanEnabled() {
		t.Fatal("scan must honor the disabled switch")
	}
	if _, err := svc.TriggerScan(ctx, admin, projectID); err == nil {
		t.Fatal("trigger must be rejected when disabled")
	}
	rows, total, _, _, err := svc.ListFindings(ctx, admin, projectID, "", "", 0, "", 1, 20)
	if err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("list on disabled = %v/%d (err %v)", rows, total, err)
	}
	summary, err := svc.Summary(ctx, admin, projectID)
	if err != nil || summary.ScanEnabled {
		t.Fatalf("summary = %+v (err %v)", summary, err)
	}
	if *requests != 0 {
		t.Fatalf("OSV called %d times, want 0", *requests)
	}
}

// 同项目并发扫描拒绝，且挂起的任务最终收敛到终态。
func TestScanConcurrencyGuard(t *testing.T) {
	svc, admin, projectID, _ := newVulnTestEnv(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"results": [][]*osvVuln{nil}})
	})
	seedAgent(t, svc, projectID, "ubuntu", "24.04", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "1", Arch: "amd64", Source: "deb"},
	})
	if _, err := svc.TriggerScan(context.Background(), admin, projectID); err != nil {
		t.Fatalf("first trigger: %v", err)
	}
	if _, err := svc.TriggerScan(context.Background(), admin, projectID); err == nil {
		t.Fatal("second trigger while running should be rejected")
	}
	run := waitRunFinished(t, svc, projectID)
	if run.Status == model.VulnScanRunning {
		t.Fatal("run must reach a terminal state")
	}
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// 修复面（#114）：计划按包聚合 + OS family 推导包管理器；下发双门控
// （remediation_enabled 总开关 + finding 归属校验）。
func TestFixPlanAndRemediate(t *testing.T) {
	svc, admin, projectID, _ := newVulnTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Queries []osvQuery `json:"queries"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		results := make([][]*osvVuln, 0, len(body.Queries))
		for _, q := range body.Queries {
			if q.Package.Name == "curl" {
				results = append(results, []*osvVuln{{
					ID: "GHSA-test-1", Aliases: []string{"CVE-2026-9999"},
					DatabaseSpecific: map[string]any{"severity": "high"},
					Affected: []osvAffected{{
						Package: osvPackage{Name: "curl", Ecosystem: q.Package.Ecosystem},
						Ranges:  []osvRange{{Events: []map[string]any{{"fixed": "9.9.9"}}}},
					}},
				}})
			} else {
				results = append(results, nil)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	})
	ctx := context.Background()

	debAgent := seedAgent(t, svc, projectID, "ubuntu", "24.04", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "2ubuntu10.1", Arch: "amd64", Source: "deb"},
	})
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	waitRunFinished(t, svc, projectID)

	plan, err := svc.FixPlan(ctx, admin, debAgent)
	if err != nil {
		t.Fatalf("fix plan: %v", err)
	}
	if plan.PackageManager != "apt-get" || len(plan.Items) != 1 || plan.Items[0].PackageName != "curl" {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.Items[0].CVEIDs[0] != "CVE-2026-9999" || plan.Items[0].FixedVersions[0] != "9.9.9" {
		t.Fatalf("plan item = %+v", plan.Items[0])
	}
	if plan.Command != "apt-get install -y -- curl" {
		t.Fatalf("command = %q", plan.Command)
	}
	// 总开关缺省关。
	if plan.RemediationEnabled {
		t.Fatal("remediation must default to disabled")
	}
	if _, _, err := svc.Remediate(ctx, admin, debAgent, plan.Items[0].FindingIDs); err == nil {
		t.Fatal("remediate must be rejected while disabled")
	}

	// 开启总开关后：下发成功，ops 任务载荷为去重包名。
	conf.GlobalConfig.Vuln.RemediationEnabled = true
	plan, err = svc.FixPlan(ctx, admin, debAgent)
	if err != nil || !plan.RemediationEnabled {
		t.Fatalf("plan after enable = %+v (err %v)", plan, err)
	}
	task, packages, err := svc.Remediate(ctx, admin, debAgent, plan.Items[0].FindingIDs)
	if err != nil {
		t.Fatalf("remediate: %v", err)
	}
	if task == nil || task.Action != model.OpsActionPackageInstall {
		t.Fatalf("task = %+v", task)
	}
	if len(packages) != 1 || packages[0] != "curl" {
		t.Fatalf("packages = %v", packages)
	}

	// rpm 系节点的计划走 dnf（直接种一条 finding，不依赖扫描）。
	rpmAgent := seedAgent(t, svc, projectID, "rocky", "9.3", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "1.el9", Arch: "x86_64", Source: "rpm"},
	})
	now := time.Now().UTC()
	if err := svc.vulns.CreateFindings(ctx, []*model.VulnerabilityFinding{{
		ProjectID: projectID, AgentID: rpmAgent, VulnerabilityID: "ROCKY-TEST-1",
		CVEID: "CVE-2026-8888", Severity: "HIGH", PackageName: "curl",
		InstalledVersion: "8.5.0-1.el9", FixedVersion: "9.9.9", Ecosystem: "Rocky Linux:9",
		Source: "osv", Status: model.VulnStatusOpen,
		FirstSeenAt: now, LastSeenAt: now, CreatedAt: now, UpdatedAt: now,
	}}); err != nil {
		t.Fatalf("seed rpm finding: %v", err)
	}
	plan, err = svc.FixPlan(ctx, admin, rpmAgent)
	if err != nil {
		t.Fatalf("rpm fix plan: %v", err)
	}
	if plan.PackageManager != "dnf" || plan.Command != "dnf install -y -- curl" {
		t.Fatalf("rpm plan = %+v", plan)
	}

	// 归属校验：把 deb 节点的 finding ID 发给 rpm 节点必须被拒。
	_, _, err = svc.Remediate(ctx, admin, rpmAgent, plan.Items[0].FindingIDs)
	if err != nil {
		t.Fatalf("own findings should pass: %v", err)
	}
	debPlan, _ := svc.FixPlan(ctx, admin, debAgent)
	_, _, err = svc.Remediate(ctx, admin, rpmAgent, debPlan.Items[0].FindingIDs)
	if err == nil {
		t.Fatal("cross-agent finding must be rejected")
	}
	// 空选择拒绝。
	if _, _, err := svc.Remediate(ctx, admin, rpmAgent, nil); err == nil {
		t.Fatal("empty selection must be rejected")
	}
}

// 插件发现入库（#123）：全量对账——首轮新增、二轮续在、缺失 resolved；
// 跨 agent 的 finding key 隔离。
func TestIngestPluginFindings(t *testing.T) {
	svc, admin, projectID, _ := newVulnTestEnv(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("plugin ingestion must not call OSV")
	})
	agentID := seedAgent(t, svc, projectID, "ubuntu", "24.04", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "1", Arch: "amd64", Source: "deb"},
	})
	ctx := context.Background()

	batch := func(ids ...string) []plugindata.VulnPluginFinding {
		out := make([]plugindata.VulnPluginFinding, 0, len(ids))
		for _, id := range ids {
			out = append(out, plugindata.VulnPluginFinding{
				VulnerabilityID: id, PackageName: "golang.org/x/net",
				InstalledVersion: "v0.20.0", FixedVersion: "v0.23.0",
				Severity: "HIGH", Ecosystem: "/srv/app/go", Title: "HTTP/2 flood",
			})
		}
		return out
	}

	n, err := svc.IngestPluginFindings(ctx, agentID, batch("CVE-2026-1111", "CVE-2026-2222"))
	if err != nil || n != 2 {
		t.Fatalf("first ingest = %d (err %v), want 2", n, err)
	}
	rows, err := svc.vulns.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %d (err %v), want 2", len(rows), err)
	}
	if rows[0].Source != "plugin-trivy" || rows[0].Severity != "HIGH" || rows[0].FixedVersion != "v0.23.0" {
		t.Fatalf("row = %+v", rows[0])
	}

	// 二轮只报一条：另一条对账 resolved。
	if _, err := svc.IngestPluginFindings(ctx, agentID, batch("CVE-2026-1111")); err != nil {
		t.Fatalf("second ingest: %v", err)
	}
	remaining, err := svc.vulns.ListForAgent(ctx, agentID, true, 0)
	if err != nil || len(remaining) != 1 || remaining[0].VulnerabilityID != "CVE-2026-1111" {
		t.Fatalf("remaining = %v (err %v)", remaining, err)
	}

	// 未知 agent 拒绝。
	if _, err := svc.IngestPluginFindings(ctx, 99999, batch("CVE-1")); err == nil {
		t.Fatal("unknown agent must be rejected")
	}
	_ = admin
}

// TestListFindingsPagingOrderAndPluginSeverity 回归：插件上报 severity 大小
// 写归一；列表分页返回归一值；严重度按语义排序（CRITICAL → HIGH → LOW）。
func TestListFindingsPagingOrderAndPluginSeverity(t *testing.T) {
	svc, admin, projectID, _ := newVulnTestEnv(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("plugin ingestion must not call OSV")
	})
	agentID := seedAgent(t, svc, projectID, "ubuntu", "24.04", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "1", Arch: "amd64", Source: "deb"},
	})
	ctx := context.Background()
	batch := []plugindata.VulnPluginFinding{
		{VulnerabilityID: "CVE-low", PackageName: "a", InstalledVersion: "1", Severity: "low", Title: "low"},
		{VulnerabilityID: "CVE-high", PackageName: "b", InstalledVersion: "1", Severity: "high", Title: "high"},
		{VulnerabilityID: "CVE-crit", PackageName: "c", InstalledVersion: "1", Severity: "critical", Title: "crit"},
	}
	if _, err := svc.IngestPluginFindings(ctx, agentID, batch); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	rows, total, page, pageSize, err := svc.ListFindings(ctx, admin, projectID, "", "", 0, "", 0, 500)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if page != 1 || pageSize != 200 {
		t.Fatalf("paging = %d/%d, want 1/200", page, pageSize)
	}
	if total != 3 || len(rows) != 3 {
		t.Fatalf("total/rows = %d/%d, want 3/3", total, len(rows))
	}
	if rows[0].Severity != "CRITICAL" || rows[1].Severity != "HIGH" || rows[2].Severity != "LOW" {
		t.Fatalf("severity order/normalization = %q,%q,%q", rows[0].Severity, rows[1].Severity, rows[2].Severity)
	}
}

// TestReconcileScopedBySource 回归：插件上报/清空只对账 plugin-trivy 来源，
// 不能把 OSV 等其它来源仍存在的 open 发现误标 resolved。
func TestReconcileScopedBySource(t *testing.T) {
	svc, _, projectID, _ := newVulnTestEnv(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("plugin ingestion must not call OSV")
	})
	ctx := context.Background()
	agentID := seedAgent(t, svc, projectID, "ubuntu", "24.04", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "1", Arch: "amd64", Source: "deb"},
	})
	now := svc.nowFn().UTC()
	osvRow := &model.VulnerabilityFinding{
		ProjectID: projectID, AgentID: agentID, VulnerabilityID: "GHSA-osv-1",
		PackageName: "curl", InstalledVersion: "8.5.0-1", Source: "osv",
		Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := svc.vulns.CreateFindings(ctx, []*model.VulnerabilityFinding{osvRow}); err != nil {
		t.Fatalf("seed osv finding: %v", err)
	}
	if _, err := svc.IngestPluginFindings(ctx, agentID, []plugindata.VulnPluginFinding{
		{VulnerabilityID: "CVE-plugin-1", PackageName: "pkg", InstalledVersion: "1", Severity: "high", Title: "plugin"},
	}); err != nil {
		t.Fatalf("ingest plugin finding: %v", err)
	}
	var gotOSV model.VulnerabilityFinding
	if err := db.GetDB().First(&gotOSV, osvRow.ID).Error; err != nil {
		t.Fatalf("reload osv finding: %v", err)
	}
	if gotOSV.Status != model.VulnStatusOpen {
		t.Fatalf("OSV finding status = %s, want open (plugin reconcile must not touch other sources)", gotOSV.Status)
	}
	if _, err := svc.IngestPluginFindings(ctx, agentID, nil); err != nil {
		t.Fatalf("empty plugin batch: %v", err)
	}
	if err := db.GetDB().First(&gotOSV, osvRow.ID).Error; err != nil {
		t.Fatalf("reload osv finding: %v", err)
	}
	if gotOSV.Status != model.VulnStatusOpen {
		t.Fatalf("OSV finding status after empty plugin batch = %s, want open", gotOSV.Status)
	}
	var pluginResolved int64
	if err := db.GetDB().Model(&model.VulnerabilityFinding{}).
		Where("agent_id = ? AND source = ? AND status = ?", agentID, "plugin-trivy", model.VulnStatusResolved).
		Count(&pluginResolved).Error; err != nil {
		t.Fatalf("count plugin findings: %v", err)
	}
	if pluginResolved != 1 {
		t.Fatalf("plugin-trivy resolved = %d, want 1", pluginResolved)
	}
}
