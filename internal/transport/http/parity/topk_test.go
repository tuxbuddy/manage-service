// topk_test.go 进程级 Top-K 指标序列的 handler 层回归（issue #54 消费面
// 与采集面）：真实 Hertz 栈 + 内存库，覆盖 agent 上报端点、控制台查询
// 端点、契约拒绝与鉴权边界。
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

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newTopKHandlerEnv 内存库 + 管理员 JWT + 挂好指标/Top-K 路由的 Hertz 实例。
func newTopKHandlerEnv(t *testing.T) (h *server.Hertz, token string, agentID, projectID uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{JWTSecret: "topk-test", TokenTTLHours: 1, AdminInitialPassword: "topk-pass"},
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
	project := &model.Project{Name: "topk-api", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-topk-api", ProjectID: project.ID, Hostname: "node-topk",
		IP: "10.0.0.12", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	_, token, err = auth.Login(ctx, "admin", "topk-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	services.Init()
	h = server.New()
	h.Use(func(ctx context.Context, c *app.RequestContext) {
		raw := strings.TrimPrefix(string(c.GetHeader("Authorization")), "Bearer ")
		user, err := auth.Authenticate(ctx, raw)
		if err != nil {
			resp.Fail(ctx, c, err)
			c.Abort()
			return
		}
		c.Next(authsvc.WithUser(ctx, user))
	})
	RegisterMetric(h)
	return h, token, agent.ID, project.ID
}

func topKDo(t *testing.T, h *server.Hertz, token, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var b *ut.Body
	headers := []ut.Header{{Key: "Authorization", Value: "Bearer " + token}}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		b = &ut.Body{Body: strings.NewReader(string(raw)), Len: len(raw)}
		headers = append(headers, ut.Header{Key: "Content-Type", Value: "application/json"})
	}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestTopKIngestAndQueryAPI：agent 经 /agents/:id/topk 上报快照 → 控制台
// 经 /projects/:id/metrics/topk 查询到按合计降序的进程序列；非 topk. 指标
// 与未认证请求被拒。
func TestTopKIngestAndQueryAPI(t *testing.T) {
	h, token, agentID, projectID := newTopKHandlerEnv(t)

	// 1) 上报：15 条目 → accepted=10, over_k=5（K 截断在 handler 面可见）。
	entries := make([]map[string]any, 0, 15)
	for i := 0; i < 15; i++ {
		entries = append(entries, map[string]any{
			"pid": 100 + i, "comm": "proc", "value": float64(15 - i),
		})
	}
	code, out := topKDo(t, h, token, http.MethodPost,
		"/api/v1/agents/"+strconv.FormatUint(agentID, 10)+"/topk",
		map[string]any{"metric": "topk.sched.wakeup_wait_ns", "entries": entries})
	if code != 200 {
		t.Fatalf("ingest status = %d body=%v", code, out)
	}
	data, _ := out["data"].(map[string]any)
	if data["accepted"] != float64(10) || data["over_k"] != float64(5) {
		t.Fatalf("ingest data = %v, want accepted=10 over_k=5", data)
	}

	// 2) 契约拒绝：无 topk. 前缀 → 4xx。
	code, _ = topKDo(t, h, token, http.MethodPost,
		"/api/v1/agents/"+strconv.FormatUint(agentID, 10)+"/topk",
		map[string]any{"metric": "cpu_usage", "entries": entries})
	if code < 400 || code >= 500 {
		t.Fatalf("non-prefix metric status = %d, want 4xx", code)
	}

	// 3) 查询：按合计降序返回 rank=1 的序列。
	from := time.Now().Add(-time.Hour).UTC().Unix()
	to := time.Now().Add(time.Hour).UTC().Unix()
	path := "/api/v1/projects/" + strconv.FormatUint(projectID, 10) +
		"/metrics/topk?metric=topk.sched.wakeup_wait_ns&from=" +
		strconv.FormatInt(from, 10) + "&to=" + strconv.FormatInt(to, 10)
	code, out = topKDo(t, h, token, http.MethodGet, path, nil)
	if code != 200 {
		t.Fatalf("query status = %d body=%v", code, out)
	}
	list, _ := out["data"].(map[string]any)["list"].([]any)
	if len(list) != 10 {
		t.Fatalf("list len = %d, want 10: %v", len(list), out)
	}
	first, _ := list[0].(map[string]any)
	if first["rank"] != float64(1) || first["pid"] != float64(100) {
		t.Fatalf("first = %v, want rank=1 pid=100", first)
	}
	if points, _ := first["points"].([]any); len(points) == 0 {
		t.Fatalf("first points empty: %v", first)
	}

	// 4) 非 topk. 指标查询 → 4xx。
	code, _ = topKDo(t, h, token, http.MethodGet,
		"/api/v1/projects/"+strconv.FormatUint(projectID, 10)+"/metrics/topk?metric=cpu_usage", nil)
	if code < 400 || code >= 500 {
		t.Fatalf("non-prefix query status = %d, want 4xx", code)
	}

	// 5) 未认证请求 401。
	code, _ = topKDo(t, h, "", http.MethodGet, path, nil)
	if code != 401 {
		t.Fatalf("unauth status = %d, want 401", code)
	}
}
