// selfupdate_test.go 自助升级控制面（manage-agent#38 M4）的 handler 层回归：
// 真实 Hertz 栈 + 内存库，覆盖清单直出形态、agent 令牌边界、事件幂等与控制台查询。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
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

const (
	suAgentToken   = "agent-secret"
	suManifestFile = `{"schema":"agent-release-manifest/v1","channel":"stable","generated_at":"2026-12-13T00:00:00Z","releases":[` +
		`{"version":"1.2.0","os":"linux","arch":"amd64","url":"https://releases.example.com/1.2.0/agent",` +
		`"sha256":"` + "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789" + `","size":10,` +
		`"signature":"` + "c2ln" + `","key_id":"de410e182810a520","released_at":"2026-12-12T00:00:00Z"}]}`
)

// newSelfUpdateEnv 内存库 + 管理员 JWT + 清单文件 + 生产同构鉴权栈。
func newSelfUpdateEnv(t *testing.T) (h *server.Hertz, token string, agentID uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(suManifestFile), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{JWTSecret: "su-test", TokenTTLHours: 1,
			AdminInitialPassword: "su-pass"},
		AgentRelease: conf.AgentReleaseConfig{ManifestPath: manifestPath},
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
	project := &model.Project{Name: "selfupdate-api", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-su-api", ProjectID: project.ID, Hostname: "node-su",
		IP: "10.0.0.11", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	_, token, err = auth.Login(ctx, "admin", "su-pass")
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
	h.Use(authmw.RequireAgentAuth(agentapp.NewService(), suAgentToken, false))
	RegisterSelfUpdate(h)
	return h, token, agent.ID
}

func suPerform(h *server.Hertz, method, path, body string, headers ...ut.Header) (int, []byte) {
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	return rec.Code, rec.Body.Bytes()
}

// 清单端点：原始 JSON 直出（不包 resp 信封），公开只读（信任锚是条目签名与制品 sha256）。
func TestSelfUpdateManifestEndpoint(t *testing.T) {
	h, _, _ := newSelfUpdateEnv(t)
	authHdr := ut.Header{Key: "X-Agent-Token", Value: suAgentToken}

	code, body := suPerform(h, http.MethodGet, "/api/v1/agent-releases/manifest", "", authHdr)
	if code != 200 {
		t.Fatalf("manifest status = %d body=%s", code, body)
	}
	if !strings.Contains(string(body), `"schema":"agent-release-manifest/v1"`) {
		t.Fatalf("manifest body not raw manifest: %s", body)
	}
	if strings.HasPrefix(string(body), `{"code"`) {
		t.Fatalf("manifest wrapped in resp envelope: %s", body)
	}
	// 清单是公开只读面（#14 的端点表如此定义：信任锚是条目级 ed25519 签名
	// 与制品 sha256，不是传输路径）⇒ 无令牌 / 错令牌都应公开读回 200。
	// 原断言写成 401，与同一次提交里 bootstrap 的公开豁免自相矛盾：现网配了
	// 共享令牌时清单被挡在 401，agent 永远拉不到清单（自助升级链路断在控制面侧）。
	if code, _ := suPerform(h, http.MethodGet, "/api/v1/agent-releases/manifest", ""); code != 200 {
		t.Fatalf("no token status = %d, want 200 (public read)", code)
	}
	if code, _ := suPerform(h, http.MethodGet, "/api/v1/agent-releases/manifest", "",
		ut.Header{Key: "X-Agent-Token", Value: "wrong"}); code != 200 {
		t.Fatalf("wrong token status = %d, want 200 (public read)", code)
	}
}

// 事件上报：批量入账 / 幂等重放 / 坏条目拒绝 / agent 令牌边界。
func TestSelfUpdateEventsEndpoint(t *testing.T) {
	h, _, agentID := newSelfUpdateEnv(t)
	path := "/api/v1/agents/" + strconv.FormatUint(agentID, 10) + "/self-update-events"
	authHdr := ut.Header{Key: "X-Agent-Token", Value: suAgentToken}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	batch := `{"events":[` +
		`{"id":"c000000000000001","ts":"` + now + `","event":"fetched","channel":"stable"},` +
		`{"id":"c000000000000002","ts":"` + now + `","event":"succeeded","to_version":"1.2.0"},` +
		`{"id":"bad","ts":"` + now + `","event":"not_a_real_event"}]}`

	code, body := suPerform(h, http.MethodPost, path, batch, authHdr)
	if code != 200 {
		t.Fatalf("ingest status = %d body=%s", code, body)
	}
	var env struct {
		Data struct {
			Accepted   int `json:"accepted"`
			Duplicates int `json:"duplicates"`
			Rejected   []struct {
				Reason string `json:"reason"`
			} `json:"rejected"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if env.Data.Accepted != 2 || env.Data.Duplicates != 0 || len(env.Data.Rejected) != 1 {
		t.Fatalf("first ingest = %+v", env.Data)
	}
	// 重放同一批：幂等去重。
	_, body = suPerform(h, http.MethodPost, path, batch, authHdr)
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode replay %s: %v", body, err)
	}
	if env.Data.Accepted != 0 || env.Data.Duplicates != 2 {
		t.Fatalf("replay ingest = %+v", env.Data)
	}
	// 缺令牌 / 错令牌 → 401。
	if code, _ := suPerform(h, http.MethodPost, path, batch); code != 401 {
		t.Fatalf("no token status = %d, want 401", code)
	}
	if code, _ := suPerform(h, http.MethodPost, path, batch,
		ut.Header{Key: "X-Agent-Token", Value: "wrong"}); code != 401 {
		t.Fatalf("wrong token status = %d, want 401", code)
	}
	// 非法请求体 → 400。
	if code, _ := suPerform(h, http.MethodPost, path, `{"events":[]}`, authHdr); code != 400 {
		t.Fatalf("empty events status = %d, want 400", code)
	}
}

// 控制台：单节点事件流与升级通道状态（JWT），未认证 401。
func TestSelfUpdateConsoleEndpoints(t *testing.T) {
	h, token, agentID := newSelfUpdateEnv(t)
	agentPath := "/api/v1/agents/" + strconv.FormatUint(agentID, 10)
	authHdr := ut.Header{Key: "X-Agent-Token", Value: suAgentToken}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	batch := `{"events":[{"id":"d000000000000001","ts":"` + now + `","event":"succeeded","to_version":"1.2.0"}]}`
	if code, body := suPerform(h, http.MethodPost, agentPath+"/self-update-events",
		batch, authHdr); code != 200 {
		t.Fatalf("ingest status = %d body=%s", code, body)
	}

	jwt := ut.Header{Key: "Authorization", Value: "Bearer " + token}
	code, body := suPerform(h, http.MethodGet, agentPath+"/self-update-events", "", jwt)
	if code != 200 {
		t.Fatalf("list status = %d body=%s", code, body)
	}
	var listEnv struct {
		Data struct {
			Total float64 `json:"total"`
			List  []any   `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &listEnv); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if listEnv.Data.Total != 1 || len(listEnv.Data.List) != 1 {
		t.Fatalf("list = %s", body)
	}

	// 非法分页参数必须归一后回显：page=-1 → 1，page_size=500 → 200，
	// 而不是把请求值原样写回响应误导前端分页器。
	code, body = suPerform(h, http.MethodGet,
		agentPath+"/self-update-events?page=-1&page_size=500", "", jwt)
	if code != 200 {
		t.Fatalf("list with bogus paging status = %d body=%s", code, body)
	}
	var paged struct {
		Data struct {
			Page     int `json:"page"`
			PageSize int `json:"page_size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &paged); err != nil {
		t.Fatalf("decode paged %s: %v", body, err)
	}
	if paged.Data.Page != 1 || paged.Data.PageSize != 200 {
		t.Fatalf("normalized paging = %+v, want page=1 page_size=200 (body=%s)", paged.Data, body)
	}

	code, body = suPerform(h, http.MethodGet, "/api/v1/agent-releases/status", "", jwt)
	if code != 200 {
		t.Fatalf("status = %d body=%s", code, body)
	}
	var statusEnv struct {
		Data struct {
			Manifest struct {
				Configured   bool   `json:"configured"`
				Channel      string `json:"channel"`
				ReleaseCount int    `json:"release_count"`
				Latest       []any  `json:"latest"`
			} `json:"manifest"`
			Events struct {
				Total           float64        `json:"total"`
				AgentsReporting float64        `json:"agents_reporting"`
				ByEvent         map[string]any `json:"by_event"`
			} `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &statusEnv); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	m := statusEnv.Data.Manifest
	if !m.Configured || m.Channel != "stable" || m.ReleaseCount != 1 || len(m.Latest) != 1 {
		t.Fatalf("manifest status = %+v body=%s", m, body)
	}
	if statusEnv.Data.Events.Total != 1 || statusEnv.Data.Events.AgentsReporting != 1 {
		t.Fatalf("events status = %+v", statusEnv.Data.Events)
	}

	// 未认证 → 401（控制台端点不走 agent 令牌）。
	if code, _ := suPerform(h, http.MethodGet, "/api/v1/agent-releases/status", ""); code != 401 {
		t.Fatalf("unauthenticated status = %d, want 401", code)
	}
	if code, _ := suPerform(h, http.MethodGet, agentPath+"/self-update-events", "",
		authHdr); code != 401 {
		t.Fatalf("agent token on console endpoint = %d, want 401", code)
	}
}

// 清单源未配置：404（agent 记 manifest_failed，不误报成功）。
func TestSelfUpdateManifestUnconfigured(t *testing.T) {
	h, _, _ := newSelfUpdateEnv(t)
	conf.GlobalConfig.AgentRelease = conf.AgentReleaseConfig{}
	code, body := suPerform(h, http.MethodGet, "/api/v1/agent-releases/manifest", "",
		ut.Header{Key: "X-Agent-Token", Value: suAgentToken})
	if code != 404 {
		t.Fatalf("unconfigured status = %d body=%s", code, body)
	}
}
