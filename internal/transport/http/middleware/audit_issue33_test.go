package middleware

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// requestIDFromHeader 端到端：平台侧带 X-Request-Id 进来，审计行必须带
// 同一个 request_id（判据 1：与平台 trace 打通）。
func TestAuditRequestIDPropagatesFromHeader(t *testing.T) {
	auth, token := newAuditTestEnv(t)
	svc := auditsvc.NewService()

	h := server.New()
	h.Use(RequireAuth(auth, nil))
	h.Use(Audit(svc))
	h.POST("/api/v1/projects/:project_id/commands/:command_id/run",
		func(ctx context.Context, c *app.RequestContext) { c.String(200, "ok") })

	body := `{}`
	ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/projects/1/commands/2/run",
		&ut.Body{Body: strings.NewReader(body), Len: len(body)},
		ut.Header{Key: "Content-Type", Value: "application/json"},
		ut.Header{Key: "Authorization", Value: "Bearer " + token},
		ut.Header{Key: "X-Request-Id", Value: "platform-trace-0001"})
	rows := waitForAuditRows(t, 1)
	if len(rows) == 0 {
		t.Fatal("no audit rows")
	}
	if rows[0].RequestID != "platform-trace-0001" {
		t.Fatalf("request_id = %q, want platform-trace-0001", rows[0].RequestID)
	}
}

// 未带 X-Request-Id 时也必须有 request_id（trace_id 或新生成，行行可用）。
func TestAuditRequestIDGeneratedWhenAbsent(t *testing.T) {
	auth, token := newAuditTestEnv(t)
	svc := auditsvc.NewService()

	h := server.New()
	h.Use(RequireAuth(auth, nil))
	h.Use(Audit(svc))
	h.POST("/api/v1/projects/:project_id/commands/:command_id/run",
		func(ctx context.Context, c *app.RequestContext) { c.String(200, "ok") })

	body := `{}`
	ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/projects/1/commands/2/run",
		&ut.Body{Body: strings.NewReader(body), Len: len(body)},
		ut.Header{Key: "Content-Type", Value: "application/json"},
		ut.Header{Key: "Authorization", Value: "Bearer " + token})
	rows := waitForAuditRows(t, 1)
	if len(rows) == 0 {
		t.Fatal("no audit rows")
	}
	if rows[0].RequestID == "" {
		t.Fatal("request_id must never be empty (判据 1)")
	}
}

// HTTP 控制台请求的主体身份：actor_type=user、actor_id=用户 ID；
// 语义动作按路由模板归一（命令下发 → command.run）。
func TestAuditHTTPActorAndSemanticAction(t *testing.T) {
	auth, token := newAuditTestEnv(t)
	svc := auditsvc.NewService()

	h := server.New()
	h.Use(RequireAuth(auth, nil))
	h.Use(Audit(svc))
	h.POST("/api/v1/projects/:project_id/commands/:command_id/run",
		func(ctx context.Context, c *app.RequestContext) { c.String(200, "ok") })

	body := `{}`
	ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/projects/1/commands/2/run",
		&ut.Body{Body: strings.NewReader(body), Len: len(body)},
		ut.Header{Key: "Content-Type", Value: "application/json"},
		ut.Header{Key: "Authorization", Value: "Bearer " + token})
	rows := waitForAuditRows(t, 1)
	if len(rows) == 0 {
		t.Fatal("no audit rows")
	}
	row := rows[0]
	if row.ActorType != model.ActorTypeUser || row.ActorID != "1" {
		t.Errorf("actor = %s/%s, want user/1", row.ActorType, row.ActorID)
	}
	if row.SemanticAction != model.SemanticCommandRun {
		t.Errorf("semantic_action = %q, want %q", row.SemanticAction, model.SemanticCommandRun)
	}
	if row.ResourceType != "command" || row.ResourceID != "2" {
		t.Errorf("resource = %s/%s, want command/2 (判据 3)", row.ResourceType, row.ResourceID)
	}
}

// 服务身份：agent 上报与系统动作不再伪装成 UserID=0 的假人。
func TestAuditServiceIdentityPerSource(t *testing.T) {
	_, _ = newAuditTestEnv(t)
	svc := auditsvc.NewService()
	ctx := context.Background()

	// agent 上报（selfupdate 调用点形态）→ service。
	svc.Record(ctx, auditsvc.Entry{
		UserID: 0, Username: "agent:12", Action: model.AuditActionWrite,
		Method: "POST", Path: "/api/v1/agents/self-update-events",
		ActorType: model.ActorTypeService, ActorID: "agent:12",
		SemanticAction: model.SemanticAgentSelfUpdate,
	})
	// 系统动作（告警引擎联动形态）→ system。
	svc.Record(ctx, auditsvc.Entry{
		UserID: 0, Username: "alert-evaluator", Action: model.AuditActionWrite,
		Method: "POST", Path: "/api/v1/alerts/auto-diagnosis/cancel",
		ActorType: model.ActorTypeSystem, ActorID: "alert-evaluator",
		SemanticAction: model.SemanticDiagnosisCancel,
	})
	// 未显式指定时按 Username/UserID 推导（agent:* → service）。
	svc.Record(ctx, auditsvc.Entry{
		UserID: 0, Username: "agent:77", Action: model.AuditActionWrite,
		Method: "POST", Path: "/x",
	})

	rows, _, err := dao.NewAuditRepository().List(ctx, dao.AuditFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byPath := map[string]*model.AuditLog{}
	for _, row := range rows {
		byPath[row.Path] = row
	}
	if row := byPath["/api/v1/agents/self-update-events"]; row == nil ||
		row.ActorType != model.ActorTypeService || row.ActorID != "agent:12" {
		t.Errorf("agent event actor = %+v, want service/agent:12", row)
	}
	if row := byPath["/api/v1/alerts/auto-diagnosis/cancel"]; row == nil ||
		row.ActorType != model.ActorTypeSystem || row.ActorID != "alert-evaluator" {
		t.Errorf("system action actor = %+v, want system/alert-evaluator", row)
	}
	if row := byPath["/x"]; row == nil || row.ActorType != model.ActorTypeService {
		t.Errorf("derived actor_type = %+v, want service (agent:* 前缀推导)", row)
	}
}

// 请求标识兜底：ctx 未注入时 Record 也生成 request_id（行行可用）。
func TestAuditRecordGeneratesRequestID(t *testing.T) {
	_, _ = newAuditTestEnv(t)
	svc := auditsvc.NewService()
	svc.Record(context.Background(), auditsvc.Entry{
		UserID: 1, Username: "u", Action: model.AuditActionWrite, Path: "/y",
	})
	rows, _, err := dao.NewAuditRepository().List(context.Background(),
		dao.AuditFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, row := range rows {
		if row.Path == "/y" && row.RequestID == "" {
			t.Fatal("request_id must be generated when ctx has none")
		}
	}
}

// 语义动作归一化（判据：unknown 动作归一而非拒绝）。
func TestSemanticActionNormalization(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"command.run", "command.run"},
		{"  Certificate.Revoke ", "certificate.revoke"},
		{"custom.thing", "custom.thing"}, // 点分扩展动作放行
		{"weird action!", "unknown"},     // 非法形态归 unknown
		{"nodot", "unknown"},             // 非点分归 unknown
		{"", ""},                         // 空串保留（不伪造）
		{model.SemanticUnknown, "unknown"},
	}
	for _, c := range cases {
		if got := model.NormalizeSemanticAction(c.in); got != c.want {
			t.Errorf("NormalizeSemanticAction(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// 高危动作集可枚举（判据 2）。
	if !model.IsHighRiskSemanticAction(model.SemanticCommandRun) {
		t.Error("command.run must be high-risk")
	}
	if model.IsHighRiskSemanticAction(model.SemanticAlertAck) {
		t.Error("alert.ack must not be high-risk")
	}
	if len(model.HighRiskSemanticActions()) == 0 {
		t.Fatal("high-risk action set must not be empty")
	}
}

// 查询过滤：按主体 / 语义动作 / 高危集合 / 请求标识 + 游标翻页（判据 2/5）。
func TestAuditQueryFiltersAndCursor(t *testing.T) {
	_, _ = newAuditTestEnv(t)
	svc := auditsvc.NewService()
	ctx := context.Background()

	mk := func(actorType, semantic, requestID string, userID uint64) {
		svc.Record(ctx, auditsvc.Entry{
			UserID: userID, Username: "u", Action: model.AuditActionWrite,
			Path: "/api/v1/filter-test", ActorType: actorType, ActorID: "1",
			SemanticAction: semantic, RequestID: requestID,
		})
	}
	mk(model.ActorTypeUser, model.SemanticCommandRun, "req-1", 1)
	mk(model.ActorTypeSystem, model.SemanticAlertAck, "req-2", 0)
	mk(model.ActorTypeUser, model.SemanticCertificateRevoke, "req-3", 1)
	mk(model.ActorTypeService, model.SemanticCommandRun, "req-4", 0)

	super := &model.User{ID: 99, Username: "root", IsSuperAdmin: true}
	list := func(f auditsvc.Filter) []*model.AuditLog {
		f.Path = "/api/v1/filter-test"
		rows, _, err := svc.List(ctx, super, f)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return rows
	}

	if rows := list(auditsvc.Filter{ActorType: model.ActorTypeSystem}); len(rows) != 1 {
		t.Errorf("actor_type filter = %d rows, want 1", len(rows))
	}
	if rows := list(auditsvc.Filter{SemanticAction: model.SemanticCommandRun}); len(rows) != 2 {
		t.Errorf("semantic_action filter = %d rows, want 2", len(rows))
	}
	// 高危集合过滤：command.run + certificate.revoke = 3 行。
	if rows := list(auditsvc.Filter{HighRisk: true}); len(rows) != 3 {
		t.Errorf("high_risk filter = %d rows, want 3", len(rows))
	}
	if rows := list(auditsvc.Filter{RequestID: "req-3"}); len(rows) != 1 {
		t.Errorf("request_id filter = %d rows, want 1", len(rows))
	}
	// 游标翻页：id DESC 全序，逐页取回且不重复。
	all := list(auditsvc.Filter{PageSize: 10})
	if len(all) != 4 {
		t.Fatalf("all rows = %d, want 4", len(all))
	}
	var got []uint64
	cursor := uint64(0)
	for {
		rows := list(auditsvc.Filter{PageSize: 2, AfterID: cursor})
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			got = append(got, row.ID)
			if cursor != 0 && row.ID >= cursor {
				t.Fatalf("cursor violated: id %d >= cursor %d", row.ID, cursor)
			}
		}
		cursor = rows[len(rows)-1].ID
	}
	if len(got) != 4 {
		t.Fatalf("cursor collected %d rows, want 4", len(got))
	}
	seen := map[uint64]bool{}
	for _, id := range got {
		if seen[id] {
			t.Fatalf("cursor returned duplicate id %d", id)
		}
		seen[id] = true
	}
}

func TestAuditCreatedWorkflowIDs(t *testing.T) {
	auth, token := newAuditTestEnv(t)
	h := server.New()
	h.Use(RequireAuth(auth, nil), Audit(auditsvc.NewService()))
	cases := []struct {
		pattern, path string
		code          int
		id            uint64
		want          string
	}{
		{"job-executions", "job-executions", 200, 101, "101"},
		{"job-executions/approvals", "job-executions/approvals", 200, 108, "108"},
		{"job-executions/:execution_id/retry", "job-executions/101/retry", 200, 110, "110"},
		{"patch-plans", "patch-plans", 200, 105, "105"},
		{"remediation/plans", "remediation/plans", 200, 106, "106"},
		{"patch-plans/:plan_id/retry", "patch-plans/105/retry", 409, 111, "105"},
		{"job-schedules", "job-schedules", 400, 112, ""},
	}
	const root = "/api/v1/projects/1/"
	expected := map[string]string{}
	for _, tc := range cases {
		h.POST("/api/v1/projects/:project_id/"+tc.pattern, func(_ context.Context, c *app.RequestContext) {
			AuditCreatedID(c, tc.id)
			c.String(tc.code, "private-body")
		})
		expected[root+tc.path] = tc.want
	}
	for _, tc := range cases {
		ut.PerformRequest(h.Engine, http.MethodPost, root+tc.path, nil, ut.Header{Key: "Authorization", Value: "Bearer " + token})
	}
	for _, row := range waitForAuditRows(t, len(cases)) {
		want, ok := expected[row.Path]
		if !ok || row.ResourceID != want || row.SemanticAction == "" || strings.Contains(row.Detail, "private-body") {
			t.Errorf("unexpected audit correspondence for %q: got ID %q want %q", row.Path, row.ResourceID, want)
		}
		delete(expected, row.Path)
	}
	if len(expected) != 0 {
		t.Errorf("missing log entries: %v", expected)
	}
}

func TestWorkflowAuditReplay(t *testing.T) {
	auth, token := newAuditTestEnv(t)
	h := server.New()
	h.Use(RequireAuth(auth, nil), Audit(auditsvc.NewService()), Idempotency(dao.NewIdempotencyRepository(), IdempotencyConfig{}))
	calls := 0
	h.POST("/api/v1/projects/:project_id/job-executions", func(_ context.Context, c *app.RequestContext) {
		calls++
		AuditCreatedID(c, 59)
		c.Data(200, "application/json", []byte(`{"code":0,"data":{"execution":{"id":59,"message":"private-result"}}}`))
	})
	for n := 0; n < 2; n++ {
		body := `{"idempotency_key":"same-job"}`
		result := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/projects/1/job-executions",
			&ut.Body{Body: strings.NewReader(body), Len: len(body)},
			ut.Header{Key: "Content-Type", Value: "application/json"},
			ut.Header{Key: "Authorization", Value: "Bearer " + token})
		if result.Code != 200 {
			t.Fatalf("request %d: %d", n, result.Code)
		}
	}
	rows := waitForAuditRows(t, 2)
	if calls != 1 || len(rows) != 2 {
		t.Fatalf("calls %d audit rows %d", calls, len(rows))
	}
	for _, row := range rows {
		if row.ResourceID != "59" || row.SemanticAction != model.SemanticJobExecute || strings.Contains(row.Detail, "private-result") {
			t.Errorf("audit mismatch for %q, ID %q", row.SemanticAction, row.ResourceID)
		}
	}
}
func TestReplayPlanResourceID(t *testing.T) {
	snapshot := &model.IdempotencyRecord{ResponseStatus: 200, ResponseBody: `{"code":0,"data":{"plan":{"id":42}}}`}
	if workflowReplayID("patch_plan", snapshot) != 42 || workflowReplayID("job_execution", snapshot) != 0 || workflowReplayID("command", snapshot) != 0 {
		t.Fatal("expected ID only for the matching resource type")
	}
	snapshot.ResponseStatus = 409
	if workflowReplayID("patch_plan", snapshot) != 0 {
		t.Fatal("rejected replay must not set result ID")
	}
	snapshot.ResponseStatus = 200
	snapshot.ResponseBody = `{"code":1,"data":{"plan":{"id":20}}}`
	if workflowReplayID("patch_plan", snapshot) != 0 {
		t.Fatal("failure must not set result ID")
	}
	snapshot.ResponseBody = "{"
	if workflowReplayID("patch_plan", snapshot) != 0 {
		t.Fatal("invalid snapshot must not set result ID")
	}
}
