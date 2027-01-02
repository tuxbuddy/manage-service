// evidence_test.go 证据查询面与处置入口的 handler 层回归：
// 真实 Hertz 监听 + JWT 鉴权中间件，验证响应信封、路由接线与未认证拒绝。
package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/network/standard"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	appservices "github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

type apiEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func doJSON(t *testing.T, method, url, token string) (int, apiEnvelope) {
	t.Helper()
	return doJSONBody(t, method, url, token, nil)
}

func doJSONBody(t *testing.T, method, url, token string, payload any) (int, apiEnvelope) {
	t.Helper()
	var rdr io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	var env apiEnvelope
	_ = json.Unmarshal(body, &env)
	return resp.StatusCode, env
}

func TestEvidenceAndRemediationHandlers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "evidence-test", TokenTTLHours: 1, AdminInitialPassword: "ev-pass",
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)
	appservices.Init()

	ctx := context.Background()
	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, adminToken, err := auth.Login(ctx, "admin", "ev-pass")
	if err != nil {
		t.Fatalf("login admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	proj := &model.Project{Name: "evidence-http", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, proj,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "ev-http-agent", ProjectID: proj.ID, Hostname: "ev-http-host",
		OSFamily: "opencloudos", Arch: "x86_64", WorkflowCapabilitiesJSON: `{"patch.assess":true,"patch.apply":true,"reboot":true,"file.distribute":true}`, AgentInstalled: true, Status: model.AgentStatusAllowed,
		LastSeenAt: now, RegisteredAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	// 证据行：patch 评估（EvidenceJSON）+ 诊断（succeeded）。
	assessment := &model.PatchAssessment{ProjectID: proj.ID, BaselineID: 1, AgentID: agent.ID,
		ResourceID: agent.AgentUUID, Hostname: agent.Hostname, ComplianceStatus: model.PatchAssessmentNonCompliant,
		MissingCount: 1, EvidenceID: "ev-patch-1", EvidenceKind: "patch.compliance", EvidenceQuality: "valid",
		EvidenceJSON: "{\"evidence_id\":\"ev-patch-1\",\"resource_id\":\"ev-http-agent\",\"kind\":\"patch.compliance\",\"quality\":\"valid\",\"source\":\"manage-service\",\"observed_at\":\"" + now.Format(time.RFC3339) + "\"}",
		EvaluatedAt:  now}
	if err := db.GetDB().Create(assessment).Error; err != nil {
		t.Fatalf("seed assessment: %v", err)
	}
	diag := &model.DiagnosisTask{ProjectID: proj.ID, AgentID: agent.ID, ResourceID: agent.AgentUUID,
		Template: "sched_offcpu", Status: model.DiagnosisTaskSucceeded, CreatedAt: now, UpdatedAt: now}
	if err := db.GetDB().Create(diag).Error; err != nil {
		t.Fatalf("seed diagnosis: %v", err)
	}
	// 待修复项：open 漏洞发现（带 fixed_version）。
	finding := &model.VulnerabilityFinding{ProjectID: proj.ID, AgentID: agent.ID, VulnerabilityID: "OSV-HTTP-1",
		CVEID: "CVE-2026-9999", Summary: "openssl crit", Severity: "CRITICAL", PackageName: "openssl",
		InstalledVersion: "3.0.1", FixedVersion: "3.0.2-1.oc9", Arch: "x86_64", Ecosystem: "OpenCloudOS:9",
		Source: "osv", Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now}
	if err := db.GetDB().Create(&model.InstancePackage{AgentID: agent.ID, Name: finding.PackageName, Version: finding.InstalledVersion, Arch: finding.Arch, Source: "rpm", CollectedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := dao.NewVulnRepository().CreateFindings(ctx, []*model.VulnerabilityFinding{finding}); err != nil {
		t.Fatalf("seed finding: %v", err)
	}

	h := server.New(server.WithListener(ln), server.WithTransport(standard.NewTransporter))
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = h.Shutdown(c)
	})
	h.Use(authmw.RequireAuth(auth, nil))
	RegisterEvidence(h)
	RegisterRemediation(h)
	RegisterPatch(h)
	go h.Spin()
	base := ""
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, derr := net.DialTimeout("tcp", ln.Addr().String(), 100*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
			base = "http://" + ln.Addr().String()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if base == "" {
		t.Fatal("server not ready")
	}

	// 1) 未认证 → 401。
	if code, _ := doJSON(t, http.MethodGet, base+"/api/v1/projects/1/evidence", ""); code != 401 {
		t.Fatalf("expected 401 without token, got %d", code)
	}
	// 2) 证据列表。
	code, env := doJSON(t, http.MethodGet,
		base+"/api/v1/projects/"+itoa(proj.ID)+"/evidence", adminToken)
	if code != 200 || env.Code != 0 {
		t.Fatalf("evidence list status=%d env=%+v", code, env)
	}
	var listData struct {
		Total int              `json:"total"`
		List  []map[string]any `json:"list"`
	}
	if err := json.Unmarshal(env.Data, &listData); err != nil {
		t.Fatalf("decode evidence list: %v", err)
	}
	if listData.Total != 2 {
		t.Fatalf("expected 2 evidence records (patch + diagnosis), got %d", listData.Total)
	}
	// 3) 按 evidence_id 取单条。
	code, env = doJSON(t, http.MethodGet,
		base+"/api/v1/projects/"+itoa(proj.ID)+"/evidence/ev-patch-1", adminToken)
	if code != 200 || env.Code != 0 {
		t.Fatalf("evidence get status=%d env=%+v", code, env)
	}
	var one struct {
		Evidence map[string]any `json:"evidence"`
	}
	if err := json.Unmarshal(env.Data, &one); err != nil || one.Evidence["evidence_id"] != "ev-patch-1" {
		t.Fatalf("unexpected evidence get: %+v err=%v", one, err)
	}
	// 4) 待修复清单。
	code, env = doJSON(t, http.MethodGet,
		base+"/api/v1/projects/"+itoa(proj.ID)+"/remediation/backlog", adminToken)
	if code != 200 || env.Code != 0 {
		t.Fatalf("backlog status=%d env=%+v", code, env)
	}
	var backlog struct {
		Backlog struct {
			Total int              `json:"total"`
			Items []map[string]any `json:"items"`
		} `json:"backlog"`
	}
	if err := json.Unmarshal(env.Data, &backlog); err != nil || backlog.Backlog.Total != 1 {
		t.Fatalf("unexpected backlog: %+v err=%v", backlog, err)
	}
	if backlog.Backlog.Items[0]["package"] != "openssl" {
		t.Fatalf("unexpected backlog item: %+v", backlog.Backlog.Items[0])
	}
	// 4b) 诊断 → 处置建议（只读）。
	code, env = doJSON(t, http.MethodGet,
		base+"/api/v1/projects/"+itoa(proj.ID)+"/remediation/suggestions?diagnosis_task_id="+itoa(diag.ID), adminToken)
	if code != 200 || env.Code != 0 {
		t.Fatalf("suggestion status=%d env=%+v", code, env)
	}
	var sug struct {
		Suggestion struct {
			DiagnosisTaskID uint64           `json:"diagnosis_task_id"`
			Items           []map[string]any `json:"items"`
		} `json:"suggestion"`
	}
	if err := json.Unmarshal(env.Data, &sug); err != nil || sug.Suggestion.DiagnosisTaskID != diag.ID || len(sug.Suggestion.Items) != 1 {
		t.Fatalf("unexpected suggestion: %+v err=%v", sug, err)
	}
	// 5) 从待修复清单创建处置计划（管理员）→ origin=remediation。
	code, env = doJSONBody(t, http.MethodPost, base+"/api/v1/projects/"+itoa(proj.ID)+"/remediation/plans", adminToken,
		map[string]any{"name": "http 处置", "min_severity": "HIGH", "agent_ids": []uint64{agent.ID}})
	if code != 200 || env.Code != 0 {
		t.Fatalf("create remediation plan status=%d env=%+v", code, env)
	}
	var planData struct {
		Plan struct {
			ID     uint64 `json:"id"`
			Origin string `json:"origin"`
			Status string `json:"status"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(env.Data, &planData); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	if planData.Plan.ID == 0 || planData.Plan.Origin != "remediation" || planData.Plan.Status != model.PatchPlanDraft {
		t.Fatalf("unexpected remediation plan: %+v", planData.Plan)
	}
	// 6) 审批 → 执行（patch.apply 一次性凭证）。
	planURL := base + "/api/v1/projects/" + itoa(proj.ID) + "/patch-plans/" + itoa(planData.Plan.ID)
	code, env = doJSONBody(t, http.MethodPost, planURL+"/approval", adminToken, map[string]any{})
	if code != 200 || env.Code != 0 {
		t.Fatalf("grant approval status=%d env=%+v", code, env)
	}
	var credData struct {
		Credential struct {
			Token string `json:"token"`
		} `json:"credential"`
	}
	if err := json.Unmarshal(env.Data, &credData); err != nil || credData.Credential.Token == "" {
		t.Fatalf("decode credential: %+v err=%v", credData, err)
	}
	code, env = doJSONBody(t, http.MethodPost, planURL+"/execute", adminToken,
		map[string]any{"approval_token": credData.Credential.Token})
	if code != 200 || env.Code != 0 {
		t.Fatalf("execute plan status=%d env=%+v", code, env)
	}
	var execData struct {
		Plan struct {
			Status  string `json:"status"`
			Targets []struct {
				OpsTaskID uint64 `json:"ops_task_id"`
			} `json:"targets"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(env.Data, &execData); err != nil {
		t.Fatalf("decode executed plan: %v", err)
	}
	if execData.Plan.Status != model.PatchPlanRunning || len(execData.Plan.Targets) != 1 || execData.Plan.Targets[0].OpsTaskID == 0 {
		t.Fatalf("unexpected executed plan: %+v", execData.Plan)
	}
	// 7) 普通成员创建处置计划 → 403。
	if _, err := auth.CreateUser(ctx, admin, authsvc.CreateUserInput{Username: "ev-member", Password: "member-pass"}); err != nil {
		t.Fatalf("create member: %v", err)
	}
	member, err := dao.NewUserRepository().GetByUsername(ctx, "ev-member")
	if err != nil {
		t.Fatalf("load member: %v", err)
	}
	if err := dao.NewProjectRepository().AddMember(ctx, &model.ProjectMember{ProjectID: proj.ID, UserID: member.ID, Role: model.ProjectRoleMember}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	_, memberToken, err := auth.Login(ctx, "ev-member", "member-pass")
	if err != nil {
		t.Fatalf("login member: %v", err)
	}
	code, _ = doJSONBody(t, http.MethodPost, base+"/api/v1/projects/"+itoa(proj.ID)+"/remediation/plans", memberToken,
		map[string]any{"name": "member 不应成功"})
	if code != 403 {
		t.Fatalf("expected 403 for member create plan, got %d", code)
	}
}
