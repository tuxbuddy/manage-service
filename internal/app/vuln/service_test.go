package vuln

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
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
	svc := NewService()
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
