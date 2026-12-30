// serviceaccount_test.go 服务账号管理端点（issue #17）的 handler 层回归：
// 一次性明文、列表无明文、吊销/轮换语义、人类超管边界与机器凭据自管理拒绝。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// newServiceAccountEnv 内存库 + 管理员 JWT + 生产同构鉴权栈（含 X-API-Key
// 分支）+ 服务账号路由。
func newServiceAccountEnv(t *testing.T) (*server.Hertz, string) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "sa-api-test", TokenTTLHours: 1, AdminInitialPassword: "sa-pass",
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	// Default 单例的 dao 在构造时捕获 gorm 句柄：跨用例（db 重建）必须先重置，
	// 否则上一个用例关闭的库句柄被复用（见 ResetDefaultForTest 注释）。
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)

	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, token, err := auth.Login(context.Background(), "admin", "sa-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	h := server.New()
	h.Use(authmw.RequireAuth(auth, nil))
	RegisterServiceAccounts(h)
	return h, token
}

// saRequest 发请求并解析信封；返回 HTTP 状态与 data 载荷。
func saRequest(t *testing.T, h *server.Hertz, method, path, token, apiKey, body string) (int, map[string]any) {
	t.Helper()
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	headers := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if token != "" {
		headers = append(headers, ut.Header{Key: "Authorization", Value: "Bearer " + token})
	}
	if apiKey != "" {
		headers = append(headers, ut.Header{Key: authmw.APIKeyHeader, Value: apiKey})
	}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	var envelope struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
	if envelope.Data == nil {
		envelope.Data = map[string]any{}
	}
	envelope.Data["_message"] = envelope.Message
	return rec.Code, envelope.Data
}

// TestServiceAccountCRUDHandlers 创建一次性明文 → 列表只回前缀 → 轮换换钥匙
// → 吊销失效；非超管 403。
func TestServiceAccountCRUDHandlers(t *testing.T) {
	h, token := newServiceAccountEnv(t)

	// 创建：明文只出现这一次。
	code, data := saRequest(t, h, http.MethodPost, "/api/v1/service-accounts", token, "",
		`{"name":"fuxi","description":"fuxi backend","scopes":["read","write"]}`)
	if code != 200 {
		t.Fatalf("create code=%d data=%v", code, data)
	}
	key, _ := data["key"].(string)
	if !strings.HasPrefix(key, authsvc.APIKeyPrefix) {
		t.Fatalf("key = %q, want msk_ 前缀", key)
	}
	sa, _ := data["service_account"].(map[string]any)
	if sa == nil {
		t.Fatalf("create 响应缺 service_account: %v", data)
	}
	prefix, _ := sa["key_prefix"].(string)
	if prefix == "" {
		t.Fatal("缺 key_prefix")
	}

	// 列表：只回前缀，响应里绝无明文。
	code, data = saRequest(t, h, http.MethodGet, "/api/v1/service-accounts", token, "", "")
	if code != 200 {
		t.Fatalf("list code=%d data=%v", code, data)
	}
	list, _ := data["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("list len = %d, want 1", len(list))
	}
	rawList, _ := json.Marshal(data)
	if strings.Contains(string(rawList), key) {
		t.Fatal("列表泄露明文密钥")
	}

	// 详情。
	code, data = saRequest(t, h, http.MethodGet, "/api/v1/service-accounts/1", token, "", "")
	if code != 200 {
		t.Fatalf("get code=%d data=%v", code, data)
	}

	// 轮换：新明文可用，旧明文立即失效。
	code, data = saRequest(t, h, http.MethodPost, "/api/v1/service-accounts/1/rotate", token, "", "")
	if code != 200 {
		t.Fatalf("rotate code=%d data=%v", code, data)
	}
	newKey, _ := data["key"].(string)
	if newKey == "" || newKey == key {
		t.Fatalf("轮换未换发新明文: %q", newKey)
	}
	auth := authsvc.Default()
	if _, err := auth.AuthenticateServiceAccount(context.Background(), key); err == nil {
		t.Fatal("旧明文轮换后必须失效")
	}
	if _, err := auth.AuthenticateServiceAccount(context.Background(), newKey); err != nil {
		t.Fatalf("新明文应可用: %v", err)
	}

	// 吊销：状态变 revoked，新明文失效。
	code, _ = saRequest(t, h, http.MethodPost, "/api/v1/service-accounts/1/revoke", token, "", "")
	if code != 200 {
		t.Fatalf("revoke code=%d", code)
	}
	if _, err := auth.AuthenticateServiceAccount(context.Background(), newKey); err == nil {
		t.Fatal("吊销后密钥必须失效")
	}
	_, data = saRequest(t, h, http.MethodGet, "/api/v1/service-accounts/1", token, "", "")
	if sa, _ := data["service_account"].(map[string]any); sa == nil || sa["status"] != "revoked" {
		t.Fatalf("详情 status = %v, want revoked", sa["status"])
	}

	// 非超管：403。
	memberToken := createMemberToken(t, auth)
	code, _ = saRequest(t, h, http.MethodGet, "/api/v1/service-accounts", memberToken, "", "")
	if code != 403 {
		t.Fatalf("member list code=%d, want 403", code)
	}
}

// TestServiceAccountDenyMachineCaller 机器凭据不得管理服务账号
// （scope=admin 的 X-API-Key 调管理面 → 403，防泄露 key 自我复制）。
func TestServiceAccountDenyMachineCaller(t *testing.T) {
	h, _ := newServiceAccountEnv(t)
	// 用人类超管签发一把 admin scope 的钥匙。
	_, key, err := authsvc.Default().CreateServiceAccount(context.Background(),
		mustAdmin(t), authsvc.CreateServiceAccountInput{
			Name: "admin-key", Scopes: []string{"admin"},
		})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 机器凭据调管理面（任意方法）→ 403。
	code, data := saRequest(t, h, http.MethodGet, "/api/v1/service-accounts", "", key, "")
	if code != 403 || !strings.Contains(data["_message"].(string), "cannot manage") {
		t.Fatalf("SA caller GET: code=%d data=%v", code, data)
	}
	code, data = saRequest(t, h, http.MethodPost, "/api/v1/service-accounts", "", key,
		`{"name":"evil","scopes":["admin"]}`)
	if code != 403 {
		t.Fatalf("SA caller POST: code=%d data=%v", code, data)
	}
}

// createMemberToken 创建普通成员并返回其 JWT。
func createMemberToken(t *testing.T, auth *authsvc.Service) string {
	t.Helper()
	ctx := context.Background()
	if _, err := auth.CreateUser(ctx, mustAdmin(t), authsvc.CreateUserInput{
		Username: "member1", Password: "member-pass",
	}); err != nil {
		t.Fatalf("create member: %v", err)
	}
	_, token, err := auth.Login(ctx, "member1", "member-pass")
	if err != nil {
		t.Fatalf("login member: %v", err)
	}
	return token
}

// mustAdmin 取超管用户。
func mustAdmin(t *testing.T) *model.User {
	t.Helper()
	admin, err := dao.NewUserRepository().GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	return admin
}

// TestEventSubscriptionsServiceAccountScopes 是 #177 的端到端回归探针：
// read-scope 机器凭据打 GET /api/v1/event-subscriptions 必须 403——
// 该端点以 IsSuperAdmin 把关，而 GET 在中间件恒判 read，旧合成主体
// （globalScopes → IsSuperAdmin=true）曾让只读 key 读到事件订阅配置
// （含 HMAC 元数据）。admin-scope key 为正控（机器超管可读）。
func TestEventSubscriptionsServiceAccountScopes(t *testing.T) {
	h, _ := newServiceAccountEnv(t)
	RegisterEvents(h)

	mk := func(name, scope string) string {
		_, key, err := authsvc.Default().CreateServiceAccount(context.Background(),
			mustAdmin(t), authsvc.CreateServiceAccountInput{Name: name, Scopes: []string{scope}})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return key
	}
	readKey := mk("read-key", "read")
	adminKey := mk("admin-key2", "admin")

	// read-scope：403（#177 修复后 IsSuperAdmin 不再合成超管位）。
	code, data := saRequest(t, h, http.MethodGet, "/api/v1/event-subscriptions", "", readKey, "")
	if code != 403 {
		t.Fatalf("read-scope GET event-subscriptions: code=%d data=%v, want 403", code, data)
	}

	// admin-scope：200 正控（机器超管可读事件面）。
	code, data = saRequest(t, h, http.MethodGet, "/api/v1/event-subscriptions", "", adminKey, "")
	if code != 200 {
		t.Fatalf("admin-scope GET event-subscriptions: code=%d data=%v, want 200", code, data)
	}
}
