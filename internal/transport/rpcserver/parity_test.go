package rpcserver

// parity_test.go RPC 面与 HTTP 面的语义对账（issue #19 交付 5）。
//
// 同一份服务账号库、同一个领域服务实例，两套传输各自走完整链路：
//   - HTTP 面：Hertz + RequireAuth（#17 中间件）+ 生成的 /api/v1/agents handler；
//   - RPC 面：真实 Kitex server（服务身份中间件 + 业务 handler）+ rpcx 客户端
//     （WithAPIKey 注入 x-api-key metadata）。
//
// 对账判据：
//  1. 同一密钥两面都收，且节点查询结果逐字段等价；
//  2. 缺凭据 RPC 拒绝（Ping 探活豁免）、人类 JWT 显式拒绝；
//  3. 吊销后两面同时 401（同一文案）；
//  4. scope 口径一致（read 键写面 403）；
//  5. 合成主体确实穿过中间件到达业务 handler（wire 级证明）。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/oekit/kitex/kitexmeta"

	agenthandler "github.com/tuxbuddy/manage-service/gen/http/handler/agent"
	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi/manageservice"
	"github.com/tuxbuddy/manage-service/rpcx"
)

// parityEnv 对账环境：认证服务 + 已起的 RPC server + HTTP 引擎 + 种子节点。
type parityEnv struct {
	auth   *authsvc.Service
	key    string // 主服务账号密钥（read+write）
	port   int
	engine *server.Hertz
}

// startParityEnv 起对账环境（内存库 → 服务账号 → 领域服务 → 种子节点 →
// 真实 Kitex server + Hertz 引擎）。
func startParityEnv(t *testing.T) *parityEnv {
	t.Helper()
	// #177 后全局 read/write 键不再合成超管位；对账环境的集成键需要全量
	// 数据面，签发 admin scope（机器超管的正规形态）。
	auth, key, _ := newAuthEnv(t, "admin")

	services.Init()

	// 种子节点：两个不同 uuid 的节点，供两面查询结果对账。
	agentSvc := agentapp.NewService()
	for i, in := range []agentapp.RegisterInput{
		{AgentUUID: "uuid-parity-a", Hostname: "node-parity-a", IP: "10.1.0.11",
			MAC: "AA:BB:CC:DD:EE:0A", OSFamily: "debian", Arch: "amd64", AgentVersion: "0.1.0"},
		{AgentUUID: "uuid-parity-b", Hostname: "node-parity-b", IP: "10.1.0.12",
			MAC: "AA:BB:CC:DD:EE:0B", OSFamily: "rpm", Arch: "arm64", AgentVersion: "0.1.0"},
	} {
		if _, err := agentSvc.Register(context.Background(), in); err != nil {
			t.Fatalf("seed agent %d: %v", i, err)
		}
	}

	// RPC 面：真实 server（与生产装配同款中间件栈）。
	port := freePort(t)
	srv, err := New(Options{
		Config:   &conf.Config{RPC: conf.RPCConfig{Enabled: true, Host: "127.0.0.1", Port: port}},
		Services: services.Get(),
		Auth:     auth,
	})
	if err != nil {
		t.Fatalf("new rpc server: %v", err)
	}
	go func() { _ = srv.Server().Run() }()
	if !waitPort(t, port, 5*time.Second) {
		t.Fatal("rpc server did not start listening")
	}
	t.Cleanup(func() {
		_ = srv.Server().Stop()
		_ = srv.Stop(context.Background())
	})

	// HTTP 面：复刻生产鉴权栈（RequireAuth）+ 生成的节点列表 handler。
	h := server.New()
	h.Use(middleware.RequireAuth(auth, nil))
	h.GET("/api/v1/agents", agenthandler.ListAgents)
	// 写面端点（scope 对账用）：read 键应在中间件层 403，handler 不可达。
	h.POST("/api/v1/repositories/:id/sync", func(ctx context.Context, c *app.RequestContext) {
		c.String(http.StatusOK, "synced")
	})
	return &parityEnv{auth: auth, key: key, port: port, engine: h}
}

// rpcCli 构造带（或不带）服务账号密钥的 rpcx 客户端。
func rpcCli(t *testing.T, port int, key string) manageservice.Client {
	t.Helper()
	opts, err := rpcx.NewOptions("127.0.0.1:"+itoa(port), 5*time.Second, rpcx.WithAPIKey(key))
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	cli, err := manageservice.NewClient(rpcx.DiscoveryName, rpcx.ClientOptions(opts)...)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return cli
}

// httpAgentItem HTTP 面节点行（对账字段子集）。
type httpAgentItem struct {
	ID        uint64 `json:"id"`
	AgentUUID string `json:"agent_uuid"`
	Hostname  string `json:"hostname"`
	IP        string `json:"ip"`
	Status    string `json:"status"`
	Online    string `json:"online"`
}

// httpAgentsBody GET /api/v1/agents 的响应信封。
type httpAgentsBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		List  []httpAgentItem `json:"list"`
		Total int64           `json:"total"`
	} `json:"data"`
}

// httpList 发起 HTTP 节点列表请求（key 空 = 不带凭据）。
func httpList(t *testing.T, env *parityEnv, key string) (int, *httpAgentsBody, string) {
	t.Helper()
	headers := []ut.Header{}
	if key != "" {
		headers = append(headers, ut.Header{Key: middleware.APIKeyHeader, Value: key})
	}
	rec := ut.PerformRequest(env.engine.Engine, http.MethodGet,
		"/api/v1/agents?page=1&page_size=20", nil, headers...)
	var body httpAgentsBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, &body, rec.Body.String()
}

// httpPost 发起 HTTP POST 请求（scope 对账用）。
func httpPost(t *testing.T, env *parityEnv, key string) (int, string) {
	t.Helper()
	headers := []ut.Header{}
	if key != "" {
		headers = append(headers, ut.Header{Key: middleware.APIKeyHeader, Value: key})
	}
	rec := ut.PerformRequest(env.engine.Engine, http.MethodPost,
		"/api/v1/repositories/1/sync", nil, headers...)
	return rec.Code, rec.Body.String()
}

// TestRPCHTTPParity 同一服务账号凭据下 RPC 面与 HTTP 面的语义对账
// （issue #19 交付 5）。
func TestRPCHTTPParity(t *testing.T) {
	env := startParityEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// --- 1. 同一密钥两面都收，节点查询结果逐字段等价 ---
	t.Run("SameCredentialAcceptedBothFaces", func(t *testing.T) {
		status, body, raw := httpList(t, env, env.key)
		if status != http.StatusOK || body.Code != 0 {
			t.Fatalf("http: status=%d body=%s", status, raw)
		}
		if body.Data.Total != 2 || len(body.Data.List) != 2 {
			t.Fatalf("http total/list = %d/%d, want 2/2 (body %s)",
				body.Data.Total, len(body.Data.List), raw)
		}
		httpByID := map[uint64]httpAgentItem{}
		for _, it := range body.Data.List {
			httpByID[it.ID] = it
		}

		got, err := rpcCli(t, env.port, env.key).ListAgents(ctx, &manageapi.ListAgentsReq{
			Page: 1, PageSize: 20,
		})
		if err != nil {
			t.Fatalf("rpc list agents: %v", err)
		}
		if got.Page == nil || got.Page.Total != int64(len(httpByID)) {
			t.Fatalf("rpc total = %+v, want %d", got.Page, len(httpByID))
		}
		for _, item := range got.Page.Items {
			h, ok := httpByID[uint64(item.Id)]
			if !ok {
				t.Fatalf("rpc agent id=%d not present on http face", item.Id)
			}
			if item.AgentUuid != h.AgentUUID || item.Hostname != h.Hostname ||
				item.Ip != h.IP || item.Status != h.Status {
				t.Fatalf("field mismatch id=%d: rpc=%+v http=%+v", item.Id, item, h)
			}
			// online 两面载体不同（bool vs online/offline 字符串），语义必须一致。
			if want := h.Online == model.AgentOnline; item.Online != want {
				t.Fatalf("online mismatch id=%d: rpc=%v http=%q", item.Id, item.Online, h.Online)
			}
		}
	})

	// --- 2. 缺凭据：RPC 业务方法拒绝、Ping 豁免；HTTP 沿用 401 文案 ---
	t.Run("MissingCredentialDenied", func(t *testing.T) {
		_, err := rpcCli(t, env.port, "").ListAgents(ctx, &manageapi.ListAgentsReq{Page: 1})
		if err == nil || !strings.Contains(err.Error(), "x-api-key") {
			t.Fatalf("rpc without key must be denied with x-api-key hint, got %v", err)
		}
		pong, err := rpcCli(t, env.port, "").Ping(ctx)
		if err != nil || pong.Message != "pong" {
			t.Fatalf("ping must stay exempt: %v", err)
		}
		status, _, raw := httpList(t, env, "")
		if status != http.StatusUnauthorized || !strings.Contains(raw, "missing bearer token") {
			t.Fatalf("http without credential: status=%d body=%s", status, raw)
		}
	})

	// --- 3. 人类 JWT 显式拒绝（判据 4：不复用人类 JWT）---
	t.Run("HumanJWTDenied", func(t *testing.T) {
		jctx := kitexmeta.WithPersistentMeta(ctx, "authorization", "Bearer eyJhbGciOiJIUzI1NiJ9")
		_, err := rpcCli(t, env.port, "").ListAgents(jctx, &manageapi.ListAgentsReq{Page: 1})
		if err == nil || !strings.Contains(err.Error(), "human JWT") {
			t.Fatalf("human JWT metadata must be rejected explicitly, got %v", err)
		}
	})

	// --- 4. 吊销后两面同时 401、同一文案 ---
	t.Run("RevokedRejectedBothFaces", func(t *testing.T) {
		admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
		if err != nil {
			t.Fatalf("load admin: %v", err)
		}
		revokedKey, view, err := createServiceAccount(ctx, env.auth, admin,
			"fuxi-parity-revoked", "read", "write")
		if err != nil {
			t.Fatalf("create sa: %v", err)
		}
		if err := env.auth.RevokeServiceAccount(ctx, admin, view.ID); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		status, _, raw := httpList(t, env, revokedKey)
		if status != http.StatusUnauthorized || !strings.Contains(raw, "revoked") {
			t.Fatalf("http revoked: status=%d body=%s", status, raw)
		}
		_, err = rpcCli(t, env.port, revokedKey).ListAgents(ctx, &manageapi.ListAgentsReq{Page: 1})
		if err == nil || !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("rpc revoked must deny with same wording, got %v", err)
		}
	})

	// --- 5. scope 口径一致：read 键写面 403、读面放行 ---
	t.Run("ScopeParity", func(t *testing.T) {
		admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
		if err != nil {
			t.Fatalf("load admin: %v", err)
		}
		readKey, _, err := createServiceAccount(ctx, env.auth, admin,
			"fuxi-parity-read", "read")
		if err != nil {
			t.Fatalf("create sa: %v", err)
		}
		// HTTP：read 键读面 200、写面 403（同一文案口径）。
		if status, _, raw := httpList(t, env, readKey); status != http.StatusOK {
			t.Fatalf("http read key GET: status=%d body=%s", status, raw)
		}
		if status, raw := httpPost(t, env, readKey); status != http.StatusForbidden ||
			!strings.Contains(raw, "does not allow write") {
			t.Fatalf("http read key POST: status=%d body=%s", status, raw)
		}
		// RPC：同键同口径。
		cli := rpcCli(t, env.port, readKey)
		if _, err := cli.ListAgents(ctx, &manageapi.ListAgentsReq{Page: 1}); err != nil {
			t.Fatalf("rpc read key list must pass: %v", err)
		}
		_, err = cli.RunCommand(ctx, &manageapi.RunCommandReq{ProjectId: 1, CommandId: 1, Operator: "x"})
		if err == nil || !strings.Contains(err.Error(), "does not allow write") {
			t.Fatalf("rpc read key run command must be denied, got %v", err)
		}
	})

	// --- 6. 合成主体穿过中间件到达业务 handler（wire 级）---
	//
	// RunCommand 的 operator 校验顺序：有主体 → 跳过 operator 必填，直接到
	// project_id 校验；无主体（直接调 handler）→ 先报 operator is required。
	// 服务端返回 project_id 报错即证明 svc:<name> 主体已随 ctx 到达 handler。
	t.Run("PrincipalReachesHandler", func(t *testing.T) {
		_, err := rpcCli(t, env.port, env.key).RunCommand(ctx, &manageapi.RunCommandReq{})
		if err == nil || !strings.Contains(err.Error(), "project_id is required") {
			t.Fatalf("want project_id validation (principal present), got %v", err)
		}
		if strings.Contains(err.Error(), "operator is required") {
			t.Fatalf("principal must skip operator requirement, got %v", err)
		}
	})
}

// createServiceAccount 便捷签发（scopes 变参），返回明文密钥与视图。
func createServiceAccount(ctx context.Context, auth *authsvc.Service, operator *model.User,
	name string, scopes ...string,
) (string, *authsvc.ServiceAccountView, error) {
	view, plaintext, err := auth.CreateServiceAccount(ctx, operator,
		authsvc.CreateServiceAccountInput{Name: name, Scopes: scopes})
	if err != nil {
		return "", nil, err
	}
	return plaintext, view, nil
}

func TestListAgentsFiltersBeforePagination(t *testing.T) {
	env := startParityEnv(t)
	ctx := t.Context()
	repo := dao.NewAgentRepository()
	project := &model.Project{Name: "delivery"}
	if err := dao.NewProjectRepository().Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	// The most recent rows must not push the matching agent off page one.
	for i, a := range []*model.Agent{
		{AgentUUID: "ready", ProjectID: project.ID, AgentInstalled: true},
		{AgentUUID: "uninstalled", ProjectID: project.ID},
		{AgentUUID: "elsewhere", ProjectID: project.ID + 1, AgentInstalled: true},
	} {
		a.Status, a.LastSeenAt = model.AgentStatusAllowed, time.Now()
		if err := repo.Create(ctx, a); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	cli := rpcCli(t, env.port, env.key)
	req := &manageapi.ListAgentsReq{Page: 1, PageSize: 1, ProjectId: int64(project.ID), OnlineOnly: true}
	got, err := cli.ListAgents(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Page == nil || got.Page.Total != 1 || len(got.Page.Items) != 1 ||
		got.Page.Items[0].AgentUuid != "ready" || !got.Page.Items[0].Online {
		t.Fatalf("filtered result = %+v", got)
	}
	req.Page = 2
	if next, err := cli.ListAgents(ctx, req); err != nil || next.Page.Total != 1 || len(next.Page.Items) != 0 {
		t.Fatalf("second page: %+v, %v", next, err)
	}
	req.ProjectId = -1
	if _, err := cli.ListAgents(ctx, req); err == nil {
		t.Fatal("negative project must not select all projects")
	}
}
