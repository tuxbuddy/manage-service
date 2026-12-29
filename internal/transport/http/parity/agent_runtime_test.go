// agent_runtime_test.go 心跳观测块（manage-agent#42/#43）的 handler 层闭环：
// 真实 Hertz 栈 + 内存库，覆盖「HTTP 心跳带块 → 落库 → 详情/运行时状态暴露」、
// 老 agent 缺块容忍与清空语义、以及运行时状态的项目可见性。
package parity

import (
	"context"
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

	hertzrouter "github.com/tuxbuddy/manage-service/gen/http/router"
)

const (
	rtAgentToken = "rt-agent-secret"
	// 心跳体样例：字段名逐一取自 manage-agent 源码（persistence.go / edge.go）。
	rtHeartbeatBody = `{"agent_version":"1.2.3",` +
		`"persistence_stats":[{"mechanism":"report_spool","limit_entries":1000,` +
		`"used_entries":12,"used_bytes":4096,"dropped_total":3,"evicted_total":1,` +
		`"dropped_by_type":{"report":3},"degraded":true,"watermark":false,"retain_sec":3600}],` +
		`"edge":{"offline":false,"offline_windows_total":4,` +
		`"last_window_start":1765000000,"last_window_end":1765000060,` +
		`"local_plan_runs_total":7,"replayed_total":42}}`
	rtOldAgentBody = `{"agent_version":"0.9.0"}`
)

// newAgentRuntimeEnv 内存库 + 管理员 JWT + 项目内节点 + 生产同构鉴权栈，
// 注册 IDL 生成路由（心跳/详情）与 runtime-status parity 路由。
func newAgentRuntimeEnv(t *testing.T) (h *server.Hertz, token string, agentID uint64) {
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
		Auth: conf.AuthConfig{JWTSecret: "rt-test", TokenTTLHours: 1, AdminInitialPassword: "rt-pass"},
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
	// 项目 + alice 成员：验证运行时状态的项目可见性。
	aliceView, err := auth.CreateUser(ctx, admin, authsvc.CreateUserInput{
		Username: "alice-rt", Password: "alice-pass",
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	alice, err := dao.NewUserRepository().GetByUsername(ctx, aliceView.Username)
	if err != nil {
		t.Fatalf("load alice: %v", err)
	}
	project := &model.Project{Name: "rt-api", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: alice.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-rt-api", ProjectID: project.ID, Hostname: "node-rt",
		IP: "10.0.0.12", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	_, token, err = auth.Login(ctx, "admin", "rt-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	services.Init()

	h = server.New()
	// 复刻生产鉴权栈：非 agent 端点校验 JWT，agent 端点交给 RequireAgentAuth。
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
	h.Use(authmw.RequireAgentAuth(agentapp.NewService(), rtAgentToken, false))
	// IDL 生成路由（POST heartbeat / GET 详情）+ 运行时状态查询端点。
	hertzrouter.GeneratedRegister(h)
	RegisterAgentRuntime(h)
	return h, token, agent.ID
}

func rtPerform(h *server.Hertz, method, path, body string, headers ...ut.Header) (int, []byte) {
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	return rec.Code, rec.Body.Bytes()
}

// TestHeartbeatBlocksRoundTrip HTTP 心跳带块 → 详情与运行时状态都能查到。
func TestHeartbeatBlocksRoundTrip(t *testing.T) {
	h, token, agentID := newAgentRuntimeEnv(t)
	agentHdr := ut.Header{Key: "X-Agent-Token", Value: rtAgentToken}
	userHdr := ut.Header{Key: "Authorization", Value: "Bearer " + token}
	detailPath := "/api/v1/agents/" + itoa(agentID)
	rtPath := detailPath + "/runtime-status"

	// 心跳 ingest：带两个观测块。
	code, body := rtPerform(h, http.MethodPost, detailPath+"/heartbeat", rtHeartbeatBody, agentHdr)
	if code != 200 {
		t.Fatalf("heartbeat status = %d body=%s", code, body)
	}

	// 详情暴露两块，字段与 agent 线上形态一致。
	code, body = rtPerform(h, http.MethodGet, detailPath, "", userHdr)
	if code != 200 {
		t.Fatalf("detail status = %d body=%s", code, body)
	}
	for _, want := range []string{
		`"persistence_stats"`, `"mechanism":"report_spool"`, `"dropped_total":3`,
		`"degraded":true`, `"retain_sec":3600`,
		`"edge"`, `"offline_windows_total":4`, `"local_plan_runs_total":7`,
		`"replayed_total":42`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("详情缺 %s: %s", want, body)
		}
	}

	// 专用端点：新鲜度 + 两块一起返回。
	code, body = rtPerform(h, http.MethodGet, rtPath, "", userHdr)
	if code != 200 {
		t.Fatalf("runtime-status status = %d body=%s", code, body)
	}
	for _, want := range []string{
		`"project_id":`, `"last_heartbeat_at"`, `"heartbeat_age_sec"`, `"online":"online"`,
		`"persistence_stats"`, `"dropped_total":3`,
		`"edge"`, `"replayed_total":42`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("runtime-status 缺 %s: %s", want, body)
		}
	}
	// 心跳刚发生：age 应接近 0（宽松断言，避免时序抖动）。
	if strings.Contains(string(body), `"heartbeat_age_sec":6`) {
		t.Errorf("heartbeat_age_sec 不应为 60s 量级: %s", body)
	}
}

// TestHeartbeatWithoutBlocksTolerated 老 agent 心跳（无块）：不报错，
// 详情/runtime-status 省略两块（清空语义），新鲜度照常刷新。
func TestHeartbeatWithoutBlocksTolerated(t *testing.T) {
	h, token, agentID := newAgentRuntimeEnv(t)
	agentHdr := ut.Header{Key: "X-Agent-Token", Value: rtAgentToken}
	userHdr := ut.Header{Key: "Authorization", Value: "Bearer " + token}
	detailPath := "/api/v1/agents/" + itoa(agentID)

	// 先带块心跳，再被老 agent 形态的心跳覆盖。
	if code, body := rtPerform(h, http.MethodPost, detailPath+"/heartbeat", rtHeartbeatBody, agentHdr); code != 200 {
		t.Fatalf("heartbeat with blocks status = %d body=%s", code, body)
	}
	if code, body := rtPerform(h, http.MethodPost, detailPath+"/heartbeat", rtOldAgentBody, agentHdr); code != 200 {
		t.Fatalf("old-agent heartbeat status = %d body=%s", code, body)
	}

	code, body := rtPerform(h, http.MethodGet, detailPath, "", userHdr)
	if code != 200 {
		t.Fatalf("detail status = %d body=%s", code, body)
	}
	if strings.Contains(string(body), `"persistence_stats"`) ||
		strings.Contains(string(body), `"edge"`) {
		t.Errorf("老 agent 心跳后详情应省略两块: %s", body)
	}
	if !strings.Contains(string(body), `"last_seen_at"`) {
		t.Errorf("详情缺 last_seen_at: %s", body)
	}

	code, body = rtPerform(h, http.MethodGet, detailPath+"/runtime-status", "", userHdr)
	if code != 200 {
		t.Fatalf("runtime-status status = %d body=%s", code, body)
	}
	if strings.Contains(string(body), `"persistence_stats"`) ||
		strings.Contains(string(body), `"edge":{`) {
		t.Errorf("老 agent 心跳后 runtime-status 应省略两块: %s", body)
	}
	if !strings.Contains(string(body), `"last_heartbeat_at"`) {
		t.Errorf("runtime-status 缺 last_heartbeat_at: %s", body)
	}
}

// TestRuntimeStatusVisibilityHTTP 项目可见性与详情一致：
// 非成员用户查 runtime-status 被拒（403），成员/超管可见。
func TestRuntimeStatusVisibilityHTTP(t *testing.T) {
	h, _, agentID := newAgentRuntimeEnv(t)
	rtPath := "/api/v1/agents/" + itoa(agentID) + "/runtime-status"

	// 未登录 → 401。
	if code, _ := rtPerform(h, http.MethodGet, rtPath, ""); code != 401 {
		t.Fatalf("anonymous status = %d, want 401", code)
	}

	// alice 是节点所属项目成员 → 200。
	aliceAuth := authsvc.NewService()
	_, aliceToken, err := aliceAuth.Login(context.Background(), "alice-rt", "alice-pass")
	if err != nil {
		t.Fatalf("alice login: %v", err)
	}
	aliceHdr := ut.Header{Key: "Authorization", Value: "Bearer " + aliceToken}
	if code, body := rtPerform(h, http.MethodGet, rtPath, "", aliceHdr); code != 200 {
		t.Fatalf("alice status = %d body=%s", code, body)
	}

	// bob 不属于该项目 → 403（与详情 GetFor 同款规则）。
	ctx := context.Background()
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if _, err := aliceAuth.CreateUser(ctx, admin, authsvc.CreateUserInput{
		Username: "bob-rt", Password: "bob-pass",
	}); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	_, bobToken, err := aliceAuth.Login(ctx, "bob-rt", "bob-pass")
	if err != nil {
		t.Fatalf("bob login: %v", err)
	}
	bobHdr := ut.Header{Key: "Authorization", Value: "Bearer " + bobToken}
	if code, body := rtPerform(h, http.MethodGet, rtPath, "", bobHdr); code != 403 {
		t.Fatalf("bob status = %d body=%s, want 403", code, body)
	}
}

// itoa 节点 ID → 路径片段。
func itoa(v uint64) string {
	return strconv.FormatUint(v, 10)
}
