// list_project_test.go issue #76：GET /api/v1/agents 的 project_id 语义——
// 非成员 403（与项目级详情/项目级列表同口径），成员过滤到该项目，
// 不传保持按操作者可见项目集合过滤。
package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	mw "github.com/oekit/middleware"

	appagent "github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// listProjectEnv 预置：admin 超管 + 非成员 bob、项目 p1/p2、各一台节点。
type listProjectEnv struct {
	auth      *authsvc.Service
	admin     *model.User
	p1, p2    uint64
	agentInP1 uint64
	agentInP2 uint64
	tokenBob  string
	tokenAdm  string
}

func newListProjectEnv(t *testing.T) *listProjectEnv {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret:            "agent-list-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
	}}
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
	if _, err := authService.CreateUser(ctx, admin, authsvc.CreateUserInput{
		Username: "bob", Password: "bob-pass", DisplayName: "bob",
	}); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	projects := dao.NewProjectRepository()
	mkProject := func(name string) uint64 {
		p := &model.Project{Name: name, OwnerID: admin.ID}
		if err := projects.Create(ctx, p); err != nil {
			t.Fatalf("create project %s: %v", name, err)
		}
		return p.ID
	}
	p1, p2 := mkProject("proj-1"), mkProject("proj-2")

	svc := appagent.NewService()
	mkAgent := func(uuid, host, mac string, projectID uint64) uint64 {
		view, err := svc.Register(ctx, appagent.RegisterInput{
			AgentUUID: uuid, Hostname: host,
			IP: "10.0.0.11", MAC: mac,
			OSName: "Ubuntu 24.04", OSFamily: "debian", OSVersionID: "24.04",
			Arch: "amd64", AgentVersion: "0.1.0",
		})
		if err != nil {
			t.Fatalf("register agent %s: %v", uuid, err)
		}
		if _, err := svc.Assign(ctx, admin, view.ID, projectID, 0); err != nil {
			t.Fatalf("assign agent %s: %v", uuid, err)
		}
		return view.ID
	}
	agentInP1 := mkAgent("uuid-p1", "node-p1", "AA:BB:CC:DD:EE:01", p1)
	agentInP2 := mkAgent("uuid-p2", "node-p2", "AA:BB:CC:DD:EE:02", p2)

	_, tokenBob, err := authService.Login(ctx, "bob", "bob-pass")
	if err != nil {
		t.Fatalf("login bob: %v", err)
	}
	_, tokenAdm, err := authService.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login admin: %v", err)
	}
	return &listProjectEnv{
		auth: authService, admin: admin, p1: p1, p2: p2,
		agentInP1: agentInP1, agentInP2: agentInP2,
		tokenBob: tokenBob, tokenAdm: tokenAdm,
	}
}

// newAgentListEngine 构造与生产同栈的最小引擎：Trace → 鉴权 → 路由。
func newAgentListEngine(t *testing.T, auth *authsvc.Service) *server.Hertz {
	t.Helper()
	h := server.New(server.WithHandleMethodNotAllowed(true))
	h.Use(mw.MinimalMiddleware()...)
	h.Use(authmw.RequireAuth(auth, nil))
	h.GET("/api/v1/agents", ListAgents)
	h.GET("/api/v1/agents/:agent_id", GetAgent)
	authmw.RegisterFallbackHandlers(h)
	return h
}

// envelope 业务错误信封（含 trace_id）。
type envelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func doJSON(t *testing.T, h *server.Hertz, method, path, token string) (int, []byte) {
	t.Helper()
	w := ut.PerformRequest(h.Engine, method, path, nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + token})
	return w.Result().StatusCode(), w.Result().Body()
}

func decodeErr(t *testing.T, body []byte) envelope {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("非 JSON 信封: %v body=%s", err, body)
	}
	return env
}

// TestListAgentsProjectIDDenyConsistency 非成员按 project_id 读列表 = 403
// no permission for project，与读单台详情（403 no permission for this agent）
// 同一 deny 形态——不再出现「列表 200 空 / 详情 403」两套语义（issue #76）。
func TestListAgentsProjectIDDenyConsistency(t *testing.T) {
	env := newListProjectEnv(t)
	h := newAgentListEngine(t, env.auth)

	// 列表：非成员 + project_id → 403 / code 1003。
	status, body := doJSON(t, h, "GET", "/api/v1/agents?project_id="+u64(env.p1), env.tokenBob)
	if status != consts.StatusForbidden {
		t.Fatalf("list status = %d, want 403 (body=%s)", status, body)
	}
	if e := decodeErr(t, body); e.Code != apperrors.CodeForbidden {
		t.Fatalf("list code = %d, want 1003 (%s)", e.Code, body)
	}

	// 详情：非成员读项目内节点 → 403 / code 1003（同形态）。
	status, body = doJSON(t, h, "GET", "/api/v1/agents/"+u64(env.agentInP1), env.tokenBob)
	if status != consts.StatusForbidden {
		t.Fatalf("detail status = %d, want 403 (body=%s)", status, body)
	}
	if e := decodeErr(t, body); e.Code != apperrors.CodeForbidden {
		t.Fatalf("detail code = %d, want 1003 (%s)", e.Code, body)
	}

	// 不传 project_id：按可见项目集合过滤，200 空列表（语义不变）。
	status, body = doJSON(t, h, "GET", "/api/v1/agents?page=1&page_size=5", env.tokenBob)
	if status != consts.StatusOK {
		t.Fatalf("unscoped status = %d, want 200 (body=%s)", status, body)
	}
	var okResp struct {
		Data struct {
			List  []any `json:"list"`
			Total int64 `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &okResp); err != nil {
		t.Fatalf("解析 200 响应失败: %v body=%s", err, body)
	}
	if okResp.Data.Total != 0 || len(okResp.Data.List) != 0 {
		t.Fatalf("bob 无项目成员资格，未传 project_id 应为空集，got total=%d", okResp.Data.Total)
	}
}

// TestListAgentsProjectIDScoped 成员按 project_id 过滤：只见本项目节点，
// 跨项目节点不出现（此前 project_id 被完全忽略）。
func TestListAgentsProjectIDScoped(t *testing.T) {
	env := newListProjectEnv(t)
	h := newAgentListEngine(t, env.auth)

	// 项目 1 的成员视角用超管代替（超管 GlobalRole 通过 Get 校验）。
	status, body := doJSON(t, h, "GET", "/api/v1/agents?project_id="+u64(env.p1)+"&page_size=50", env.tokenAdm)
	if status != consts.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", status, body)
	}
	var okResp struct {
		Data struct {
			List []struct {
				Id        uint64 `json:"id"`
				ProjectId uint64 `json:"project_id"`
			} `json:"list"`
			Total int64 `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &okResp); err != nil {
		t.Fatalf("解析响应失败: %v body=%s", err, body)
	}
	if okResp.Data.Total == 0 {
		t.Fatalf("p1 应至少包含一台节点: %s", body)
	}
	for _, a := range okResp.Data.List {
		if a.ProjectId != env.p1 {
			t.Fatalf("跨项目节点泄漏: agent %d project=%d, want %d", a.Id, a.ProjectId, env.p1)
		}
		if a.Id == env.agentInP2 {
			t.Fatal("项目 2 的节点不应出现在项目 1 的列表里")
		}
	}

	// 不存在的项目：404（loadProject 先于成员判定）。
	status, _ = doJSON(t, h, "GET", "/api/v1/agents?project_id=999999", env.tokenAdm)
	if status != consts.StatusNotFound {
		t.Fatalf("missing project status = %d, want 404", status)
	}
}

// u64 供 URL 拼接。
func u64(v uint64) string { return strconv.FormatUint(v, 10) }
