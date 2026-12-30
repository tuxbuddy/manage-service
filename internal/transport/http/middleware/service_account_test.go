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
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// newServiceAccountMWEnv 内存库 + 超管 + 指定 scope 的服务账号，
// 返回（认证服务, 明文密钥, 服务账号视图）。每个用例重建环境并清空
// 进程级限流器（sync.Map 跨用例残留会让配额被上一个用例耗掉）。
func newServiceAccountMWEnv(t *testing.T, scopes ...string) (
	*authsvc.Service, string, *authsvc.ServiceAccountView,
) {
	t.Helper()
	ResetServiceAccountLimitersForTest()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret:            "sa-mw-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
	}, Audit: conf.AuditConfig{ReadEnabled: false}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if len(scopes) == 0 {
		scopes = []string{"read", "write"}
	}
	view, plaintext, err := auth.CreateServiceAccount(context.Background(), admin,
		authsvc.CreateServiceAccountInput{Name: "fuxi-test", Scopes: scopes})
	if err != nil {
		t.Fatalf("create service account: %v", err)
	}
	return auth, plaintext, view
}

// saEngine 复刻生产中间件栈（RequireAuth → Audit 可选）+ 测试端点：
// GET 读端点、POST 写端点、POST 管理面端点。
func saEngine(auth *authsvc.Service, withAudit bool) *server.Hertz {
	h := server.New()
	h.Use(RequireAuth(auth, nil))
	if withAudit {
		h.Use(Audit(auditsvc.NewService()))
	}
	h.GET("/api/v1/agents", func(ctx context.Context, c *app.RequestContext) {
		user, ok := authsvc.UserFrom(ctx)
		if !ok {
			c.String(500, "no user")
			return
		}
		sa, isSA := authsvc.ServiceAccountFrom(ctx)
		meta, hasMeta := authsvc.TokenInfoFrom(ctx)
		c.String(200, "user="+user.Username+
			" sa="+boolStr(isSA && sa != nil)+
			" src="+meta.Src+" jti="+meta.JTI+" meta="+boolStr(hasMeta))
	})
	h.POST("/api/v1/repositories/1/sync", func(ctx context.Context, c *app.RequestContext) {
		c.String(200, "synced")
	})
	h.POST("/api/v1/alert-channels", func(_ context.Context, c *app.RequestContext) { c.String(200, "bound") })
	h.POST("/api/v1/projects/:project_id/alert-silences", func(_ context.Context, c *app.RequestContext) { c.String(200, "silenced") })
	h.POST("/api/v1/users", func(ctx context.Context, c *app.RequestContext) {
		c.String(200, "created")
	})
	return h
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func saPerform(h *server.Hertz, method, path, key string) (int, string) {
	var b *ut.Body
	if method == http.MethodPost {
		b = &ut.Body{Body: strings.NewReader("{}"), Len: 2}
	}
	headers := []ut.Header{}
	if key != "" {
		headers = append(headers, ut.Header{Key: APIKeyHeader, Value: key})
	}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	return rec.Code, rec.Body.String()
}

// TestAPIKeyAuthSuccessAndPrincipal 有效密钥：200 + 合成主体/审计元信息
// 注入 ctx（判据 3 的前提）；Bearer JWT 行为不变（判据 4 向后兼容）。
func TestAPIKeyAuthSuccessAndPrincipal(t *testing.T) {
	auth, key, _ := newServiceAccountMWEnv(t, "read")
	h := saEngine(auth, false)

	code, body := saPerform(h, http.MethodGet, "/api/v1/agents", key)
	if code != 200 {
		t.Fatalf("status = %d body=%s", code, body)
	}
	for _, want := range []string{
		"user=svc:fuxi-test", "sa=true", "src=api-key", "meta=true",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %s, want contains %q", body, want)
		}
	}
	// Bearer JWT 仍可用（判据 4 向后兼容）：同一端点换凭据形态语义不变。
	_, token, err := auth.Login(context.Background(), "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/agents", nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + token})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "user=admin") {
		t.Fatalf("bearer: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 无任何凭据：保持既有 401 文案。
	code, body = saPerform(h, http.MethodGet, "/api/v1/agents", "")
	if code != 401 || !strings.Contains(body, "missing bearer token") {
		t.Fatalf("no cred: code=%d body=%s", code, body)
	}
}

// TestAPIKeyAuthFailures 错误/畸形/吊销/过期密钥的拒绝路径（401 语义）。
func TestAPIKeyAuthFailures(t *testing.T) {
	auth, key, view := newServiceAccountMWEnv(t, "read")
	h := saEngine(auth, false)

	bad := key[:len(key)-1] + "0"
	if bad == key {
		bad = key[:len(key)-1] + "1"
	}
	cases := []struct {
		name string
		key  string
		want string
	}{
		{"wrong", bad, "invalid api key"},
		{"malformed", "msk_short", "invalid api key"},
		{"garbage", "hello", "invalid api key"},
	}
	for _, tc := range cases {
		code, body := saPerform(h, http.MethodGet, "/api/v1/agents", tc.key)
		if code != 401 || !strings.Contains(body, tc.want) {
			t.Errorf("%s: code=%d body=%s, want 401 %q", tc.name, code, body, tc.want)
		}
	}
	// 吊销即时生效。
	admin, err := dao.NewUserRepository().GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if err := auth.RevokeServiceAccount(context.Background(), admin, view.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	code, body := saPerform(h, http.MethodGet, "/api/v1/agents", key)
	if code != 401 || !strings.Contains(body, "revoked") {
		t.Fatalf("revoked: code=%d body=%s", code, body)
	}
}

// TestAPIKeyScopeDeny scope 与端点风险比对（判据 2）：read 键写被拒、
// write 键管理面被拒、对应 scope 内放行。
func TestAPIKeyScopeDeny(t *testing.T) {
	auth, readKey, _ := newServiceAccountMWEnv(t, "read")
	h := saEngine(auth, false)

	// read 键：GET 放行。
	if code, _ := saPerform(h, http.MethodGet, "/api/v1/agents", readKey); code != 200 {
		t.Fatalf("read key GET = %d, want 200", code)
	}
	// read 键：写端点 403（scope 不含 write）。
	code, body := saPerform(h, http.MethodPost, "/api/v1/repositories/1/sync", readKey)
	if code != 403 || !strings.Contains(body, "does not allow write") {
		t.Fatalf("read key POST write: code=%d body=%s", code, body)
	}

	auth2, writeKey, _ := newServiceAccountMWEnv(t, "write")
	h2 := saEngine(auth2, false)
	for _, path := range []string{"/api/v1/alert-channels", "/api/v1/projects/17/alert-silences"} {
		if code, body := saPerform(h2, http.MethodPost, path, writeKey); code != 403 || !strings.Contains(body, "does not allow admin") {
			t.Fatalf("write key on %s = %d %s", path, code, body)
		}
	}
	// write 键：写端点放行、读端点放行。
	if code, _ := saPerform(h2, http.MethodPost, "/api/v1/repositories/1/sync", writeKey); code != 200 {
		t.Fatalf("write key POST write = %d, want 200", code)
	}
	// write 键：管理面（admin 风险）403。
	code, body = saPerform(h2, http.MethodPost, "/api/v1/users", writeKey)
	if code != 403 || !strings.Contains(body, "does not allow admin") {
		t.Fatalf("write key POST admin: code=%d body=%s", code, body)
	}

	auth3, adminKey, _ := newServiceAccountMWEnv(t, "admin")
	h3 := saEngine(auth3, false)
	if code, _ := saPerform(h3, http.MethodPost, "/api/v1/users", adminKey); code != 200 {
		t.Fatalf("admin key POST admin = %d, want 200", code)
	}
}

// TestAPIKeyAuditPrincipal 审计以服务身份记录（判据 3）：username =
// svc:<name>，Detail 带 api-key 来源与密钥前缀（区分「用哪把钥匙」）。
func TestAPIKeyAuditPrincipal(t *testing.T) {
	auth, key, _ := newServiceAccountMWEnv(t, "write")
	h := saEngine(auth, true)

	code, body := saPerform(h, http.MethodPost, "/api/v1/repositories/1/sync", key)
	if code != 200 {
		t.Fatalf("status = %d body=%s", code, body)
	}
	rows := waitForAuditRows(t, 1)
	var found bool
	for _, row := range rows {
		if strings.HasPrefix(row.Username, "svc:") && row.Path == "/api/v1/repositories/1/sync" {
			found = true
			if !strings.Contains(row.Detail, "src=api-key") {
				t.Errorf("audit detail = %q, want src=api-key", row.Detail)
			}
			if !strings.Contains(row.Detail, "jti=msk_") {
				t.Errorf("audit detail = %q, want jti=msk_ 前缀", row.Detail)
			}
		}
	}
	if !found {
		var got []string
		for _, row := range rows {
			got = append(got, row.Username+" "+row.Path+" "+row.Detail)
		}
		t.Fatalf("未找到服务身份审计行: %v", got)
	}
}

// TestAPIKeyRateLimit 按 key / 按 IP 限流（镜像 agentEndpointLimiters）：
// 突发超预算后拿 429，正常速率内不受影响。
func TestAPIKeyRateLimit(t *testing.T) {
	auth, key, _ := newServiceAccountMWEnv(t, "read")
	h := saEngine(auth, false)

	okCount, limited := 0, 0
	// 突发 30 次（IP/key 预算均为 20）：前段 200，超出 429。
	for i := 0; i < 30; i++ {
		rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/agents", nil, ut.Header{Key: APIKeyHeader, Value: key})
		code := rec.Code
		switch code {
		case 200:
			okCount++
		case 429:
			if string(rec.Header().Peek("Retry-After")) != "1" {
				t.Fatal("429 missing retry budget")
			}
			limited++
		default:
			t.Fatalf("意外状态码 %d (i=%d)", code, i)
		}
	}
	if okCount == 0 || limited == 0 {
		t.Fatalf("限流未生效: ok=%d limited=%d", okCount, limited)
	}
}
