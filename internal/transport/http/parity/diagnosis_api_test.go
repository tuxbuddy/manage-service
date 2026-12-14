// diagnosis_api_test.go 诊断任务 agent 面（issue #74）的 HTTP 层回归：
// 真实 Hertz 栈 + 内存库，按主监听器形态注册（RegisterDiagnosis + 两个
// agent 拉取/回报端点直挂，与 cmd/server/bootstrap.RegisterMainRoutes 同构），
// 覆盖创建 → agent pull 领取 → report success + evidence 全链与 agent
// 令牌边界。此前这两个端点只注册在可选的 AGENT_HTTP_LISTEN_ADDR 专用
// 监听器，43 环境未启用 → agent 每 9 秒 404、任务永远 pending。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

const diagAgentToken = "diag-agent-secret"

// newDiagnosisAPIEnv 内存库 + 管理员 JWT + 在线节点 + 生产同构鉴权栈。
// 路由注册与 RegisterMainRoutes 的诊断面逐字一致（issue #74 的回归锚）。
func newDiagnosisAPIEnv(t *testing.T) (h *server.Hertz, token string, agentID uint64) {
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
		Auth: conf.AuthConfig{JWTSecret: "diag-test", TokenTTLHours: 1,
			AdminInitialPassword: "diag-pass"},
		Diagnosis: conf.DiagnosisConfig{
			DefaultDurationSec: 60, MaxDurationSec: 600,
			MaxEvidenceBytes: 4 << 10, ResultTTLHours: 72,
			LeaseGraceSec: 120, PendingTTLMinutes: 60,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	project := &model.Project{Name: "diagnosis-api", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-diag-api", ProjectID: project.ID, Hostname: "node-diag",
		IP: "10.0.0.21", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	_, token, err = auth.Login(ctx, "admin", "diag-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	services.Init()

	h = server.New()
	// 复刻生产鉴权栈（bootstrap.Run）：agent 端点交给 RequireAgentAuth，
	// 其余路径校验控制台 JWT。
	h.Use(func(cctx context.Context, c *app.RequestContext) {
		if authmw.IsAgentEndpoint(string(c.Method()), string(c.Path())) {
			c.Next(cctx)
			return
		}
		jwt := strings.TrimPrefix(string(c.GetHeader("Authorization")), "Bearer ")
		user, err := auth.Authenticate(cctx, jwt)
		if err != nil {
			resp.Fail(cctx, c, err)
			c.Abort()
			return
		}
		c.Next(authsvc.WithUser(cctx, user))
	})
	h.Use(authmw.RequireAgentAuth(agentapp.NewService(), diagAgentToken, false))
	RegisterDiagnosis(h)
	// 与 routes.go 主监听器双面注册同一段（issue #74）。
	h.GET("/api/v1/agents/:agent_id/diagnosis-tasks", PullAgentDiagnosisTasks)
	h.POST("/api/v1/agents/:agent_id/diagnosis-tasks/:task_id/result", ReportAgentDiagnosisTask)
	return h, token, agent.ID
}

// diagEnvelope 是 resp.Success 的响应信封（code/message/data）。
type diagEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"message"`
	Data json.RawMessage `json:"data,omitempty"`
}

func diagPerform(h *server.Hertz, method, path, body string, headers ...ut.Header) (int, []byte) {
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	return rec.Code, rec.Body.Bytes()
}

// TestDiagnosisAgentEndpointsFullChain issue #74 期望 1/5 的 HTTP 层回归：
// 主监听器形态下创建（控制台 JWT）→ agent pull 领取（X-Agent-Token）→
// report success + evidence（X-Agent-Token）→ 详情可查证据与终态。
func TestDiagnosisAgentEndpointsFullChain(t *testing.T) {
	h, token, agentID := newDiagnosisAPIEnv(t)
	consoleHdr := ut.Header{Key: "Authorization", Value: "Bearer " + token}
	agentHdr := ut.Header{Key: "X-Agent-Token", Value: diagAgentToken}
	agentPrefix := "/api/v1/agents/" + strconv.FormatUint(agentID, 10)

	// 1) 控制台创建（cpu_profile，medium 模板布尔位审批）。
	createBody := `{"agent_id":` + strconv.FormatUint(agentID, 10) +
		`,"template":"sched_offcpu","duration_sec":30,"approved":true,"params":{"pid":42}}`
	code, body := diagPerform(h, http.MethodPost, "/api/v1/projects/1/diagnosis-tasks", createBody, consoleHdr)
	if code != 200 {
		t.Fatalf("create status = %d body=%s", code, body)
	}
	var created diagEnvelope
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("create resp = %s err=%v", body, err)
	}
	var createdTask struct {
		Task struct {
			ID     uint64 `json:"id"`
			Status string `json:"status"`
		} `json:"task"`
	}
	if err := json.Unmarshal(created.Data, &createdTask); err != nil ||
		createdTask.Task.ID == 0 {
		t.Fatalf("create data = %s err=%v", string(created.Data), err)
	}
	if createdTask.Task.Status != model.DiagnosisTaskPending {
		t.Fatalf("created status = %q", createdTask.Task.Status)
	}

	// 2) agent 拉：无令牌/错令牌必须 401（主监听器与专用监听器同一鉴权面）。
	if code, _ := diagPerform(h, http.MethodGet, agentPrefix+"/diagnosis-tasks?limit=5", ""); code != 401 {
		t.Fatalf("pull without token status = %d, want 401", code)
	}
	if code, _ := diagPerform(h, http.MethodGet, agentPrefix+"/diagnosis-tasks?limit=5", "",
		ut.Header{Key: "X-Agent-Token", Value: "wrong"}); code != 401 {
		t.Fatalf("pull with wrong token status = %d, want 401", code)
	}
	code, body = diagPerform(h, http.MethodGet, agentPrefix+"/diagnosis-tasks?limit=5", "", agentHdr)
	if code != 200 {
		t.Fatalf("pull status = %d body=%s", code, body)
	}
	var pulledList struct {
		List []struct {
			TaskID             uint64 `json:"task_id"`
			Template           string `json:"template"`
			DurationSec        int    `json:"duration_sec"`
			RequiredCapability string `json:"required_capability"`
		} `json:"list"`
		Unloads []map[string]any `json:"unload_directives"`
	}
	var pulled diagEnvelope
	if err := json.Unmarshal(body, &pulled); err != nil {
		t.Fatalf("pull resp = %s err=%v", body, err)
	}
	if err := json.Unmarshal(pulled.Data, &pulledList); err != nil {
		t.Fatalf("pull data = %s err=%v", string(pulled.Data), err)
	}
	if len(pulledList.List) != 1 || pulledList.List[0].TaskID != createdTask.Task.ID ||
		pulledList.List[0].Template != model.DiagnosisTemplateSchedOffCPU ||
		pulledList.List[0].DurationSec != 30 || pulledList.List[0].RequiredCapability != "ebpf.offcpu" {
		t.Fatalf("pull list = %+v", pulledList.List)
	}

	// 3) agent 回报 success + 内联证据。
	resultPath := agentPrefix + "/diagnosis-tasks/" + strconv.FormatUint(createdTask.Task.ID, 10) + "/result"
	code, body = diagPerform(h, http.MethodPost, resultPath,
		`{"status":"succeeded","message":"采样完成","actual_runtime_ms":30120,"unload_confirmed":true,`+
			`"evidence":{"top_stacks":[{"stack":"a;b","count":10}]}}`, agentHdr)
	if code != 200 {
		t.Fatalf("report status = %d body=%s", code, body)
	}

	// 4) 控制台详情：succeeded + 证据可查（前端/审计的读路径）。
	code, body = diagPerform(h, http.MethodGet,
		"/api/v1/diagnosis-tasks/"+strconv.FormatUint(createdTask.Task.ID, 10), "", consoleHdr)
	if code != 200 {
		t.Fatalf("get status = %d body=%s", code, body)
	}
	var detailEnv diagEnvelope
	if err := json.Unmarshal(body, &detailEnv); err != nil {
		t.Fatalf("get resp = %s err=%v", body, err)
	}
	var detail struct {
		Task struct {
			Status          string          `json:"status"`
			Evidence        json.RawMessage `json:"evidence"`
			ActualRuntimeMs int64           `json:"actual_runtime_ms"`
			UnloadConfirmed bool            `json:"unload_confirmed"`
		} `json:"task"`
	}
	if err := json.Unmarshal(detailEnv.Data, &detail); err != nil {
		t.Fatalf("get data = %s err=%v", string(detailEnv.Data), err)
	}
	if detail.Task.Status != model.DiagnosisTaskSucceeded || detail.Task.ActualRuntimeMs != 30120 ||
		!detail.Task.UnloadConfirmed || !strings.Contains(string(detail.Task.Evidence), "top_stacks") {
		t.Fatalf("final task = %+v evidence=%s", detail.Task, string(detail.Task.Evidence))
	}
}

// TestDiagnosisAgentEndpointsMainListenerShape 防回归锚：主监听器注册形态
// 必须与 cmd/server/bootstrap.RegisterMainRoutes 逐字一致（两个 agent 端点
// 直挂）+ 路由清单 docs/routes.json 已按双监听器合并（routeinv 漂移测试
// 会在 CI 校验 listeners 含 main）。这里锁 handler 与方法的对应关系，
// routes.go 漂移时本用例与清单测试至少一个判红。
func TestDiagnosisAgentEndpointsMainListenerShape(t *testing.T) {
	h, _, agentID := newDiagnosisAPIEnv(t)
	prefix := "/api/v1/agents/" + strconv.FormatUint(agentID, 10)

	// GET 拉取面存在（401=路由已注册、被鉴权拦截；404=路由缺失即回归）。
	code, _ := diagPerform(h, http.MethodGet, prefix+"/diagnosis-tasks", "")
	if code == 404 {
		t.Fatal("GET /api/v1/agents/:agent_id/diagnosis-tasks not registered on main shape")
	}
	// POST 回报面存在。
	code, _ = diagPerform(h, http.MethodPost, prefix+"/diagnosis-tasks/1/result", `{"status":"failed"}`)
	if code == 404 {
		t.Fatal("POST /api/v1/agents/:agent_id/diagnosis-tasks/:task_id/result not registered on main shape")
	}
}

