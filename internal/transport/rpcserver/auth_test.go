package rpcserver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/oekit/kitex/kitexmeta"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/rpcx"
)

// newAuthEnv 内存库 + 超管 + 指定 scope 的服务账号，返回
// （认证服务, 明文密钥, 服务账号视图）。与 HTTP 面 service_account_test
// 同款环境（同一套 store 才谈得上两面语义一致）。
func newAuthEnv(t *testing.T, scopes ...string) (
	*authsvc.Service, string, *authsvc.ServiceAccountView,
) {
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
		JWTSecret:            "rpc-auth-test-secret",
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
		authsvc.CreateServiceAccountInput{Name: "fuxi-rpc", Scopes: scopes})
	if err != nil {
		t.Fatalf("create service account: %v", err)
	}
	return auth, plaintext, view
}

// withKey 把服务账号密钥写进持久 metainfo（复刻 rpcx 客户端注入口径）。
func withKey(ctx context.Context, key string) context.Context {
	return kitexmeta.WithPersistentMeta(ctx, rpcx.APIKeyMetaKey, key)
}

// assertAuthError 断言是 401/403 BizError 且文案含 want。
func assertAuthError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("must be rejected, got nil error")
	}
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("error = %v (%T), want BizError", err, err)
	}
	if biz.HTTPCode != 401 && biz.HTTPCode != 403 {
		t.Fatalf("http code = %d, want 401/403 (msg %q)", biz.HTTPCode, biz.Message)
	}
	if !strings.Contains(biz.Message, want) {
		t.Fatalf("message = %q, want contains %q", biz.Message, want)
	}
}

// TestAuthPingExempt 探活豁免：无任何凭据也放行（探针不带凭据，与 HTTP
// 面健康检查 skip 同口径）。
func TestAuthPingExempt(t *testing.T) {
	auth, _, _ := newAuthEnv(t)
	ctx, err := authenticateRPC(auth, context.Background(), "Ping")
	if err != nil {
		t.Fatalf("ping must be exempt, got %v", err)
	}
	if ctx == nil {
		t.Fatal("ctx must pass through")
	}
}

// TestAuthMissingKeyDenied 缺凭据的业务方法必须 401，文案指路 metadata 键。
func TestAuthMissingKeyDenied(t *testing.T) {
	auth, _, _ := newAuthEnv(t)
	_, err := authenticateRPC(auth, context.Background(), "ListAgents")
	assertAuthError(t, err, "x-api-key")
}

// TestAuthHumanJWTDenied 人类 JWT（authorization metadata）显式拒绝且文案
// 指明「RPC 面不收人类 JWT」——判据 4「不复用人类 JWT」的可证伪表述。
func TestAuthHumanJWTDenied(t *testing.T) {
	auth, _, _ := newAuthEnv(t)
	for _, put := range []func(context.Context) context.Context{
		func(ctx context.Context) context.Context {
			return kitexmeta.WithPersistentMeta(ctx, AuthorizationMetaKey, "Bearer eyJhbGciOiJIUzI1NiJ9")
		},
		func(ctx context.Context) context.Context {
			return kitexmeta.WithTransientMeta(ctx, AuthorizationMetaKey, "Bearer eyJhbGciOiJIUzI1NiJ9")
		},
	} {
		_, err := authenticateRPC(auth, put(context.Background()), "ListAgents")
		assertAuthError(t, err, "human JWT")
	}
}

// TestAuthValidKeyInjectsPrincipal 有效密钥：合成主体三件套入 ctx
// （svc:<name> + TokenMeta{api-key, 前缀} + ServiceAccount），与 HTTP 面同口径。
func TestAuthValidKeyInjectsPrincipal(t *testing.T) {
	// #177 后超管合成只认 admin scope：本用例断言「机器集成键的超管数据面」，
	// 因此签发 admin scope 集成键（read/write 全局键不再越过 handler 层超管闸）。
	auth, key, view := newAuthEnv(t, "admin")
	ctx, err := authenticateRPC(auth, withKey(context.Background(), key), "ListAgents")
	if err != nil {
		t.Fatalf("valid key must pass: %v", err)
	}
	user, ok := authsvc.UserFrom(ctx)
	if !ok {
		t.Fatal("principal must be injected")
	}
	if user.Username != "svc:fuxi-rpc" {
		t.Fatalf("username = %q, want svc:fuxi-rpc", user.Username)
	}
	if !user.IsSuperAdmin {
		t.Fatal("service principal must carry super-admin data scope (issue #17)")
	}
	meta, ok := authsvc.TokenInfoFrom(ctx)
	if !ok || meta.Src != authsvc.TokenSourceAPIKey || meta.JTI != view.KeyPrefix {
		t.Fatalf("token meta = %+v ok=%v, want src=api-key jti=%q", meta, ok, view.KeyPrefix)
	}
	sa, ok := authsvc.ServiceAccountFrom(ctx)
	if !ok || sa.ID != view.ID {
		t.Fatalf("service account = %+v ok=%v, want id %d", sa, ok, view.ID)
	}
}

// TestAuthTransidentKeyAccepted 瞬时 metainfo 兜底：手写客户端走瞬时段
// 同样认（持久头优先的读取口径不排它）。
func TestAuthTransidentKeyAccepted(t *testing.T) {
	auth, key, _ := newAuthEnv(t)
	ctx := kitexmeta.WithTransientMeta(context.Background(), rpcx.APIKeyMetaKey, key)
	if _, err := authenticateRPC(auth, ctx, "ListAgents"); err != nil {
		t.Fatalf("transient metadata key must be accepted: %v", err)
	}
}

// TestAuthRejectsBadKeys 错误/畸形密钥与 HTTP 面同一套 401 文案
// （同一 store 同一方法——对账语义）。
func TestAuthRejectsBadKeys(t *testing.T) {
	auth, key, _ := newAuthEnv(t)
	bad := key[:len(key)-1] + "0"
	if bad == key {
		bad = key[:len(key)-1] + "1"
	}
	for _, tc := range []struct {
		name string
		key  string
		want string
	}{
		{"wrong", bad, "invalid api key"},
		{"malformed", "msk_short", "invalid api key"},
		{"garbage", "human-jwt-looking-value", "invalid api key"},
	} {
		_, err := authenticateRPC(auth, withKey(context.Background(), tc.key), "ListAgents")
		assertAuthError(t, err, tc.want)
	}
}

// TestAuthRevokedDenied 吊销即时生效（401，与 HTTP 面同文案）。
func TestAuthRevokedDenied(t *testing.T) {
	auth, key, view := newAuthEnv(t)
	admin, err := dao.NewUserRepository().GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if err := auth.RevokeServiceAccount(context.Background(), admin, view.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_, err = authenticateRPC(auth, withKey(context.Background(), key), "ListAgents")
	assertAuthError(t, err, "revoked")
}

// TestAuthExpiredDenied 过期即拒（401，与 HTTP 面同文案）。
func TestAuthExpiredDenied(t *testing.T) {
	auth, key, view := newAuthEnv(t)
	past := time.Now().UTC().Add(-time.Minute)
	if err := dao.NewServiceAccountRepository().Update(context.Background(), view.ID,
		map[string]any{"expires_at": past}); err != nil {
		t.Fatalf("expire: %v", err)
	}
	_, err := authenticateRPC(auth, withKey(context.Background(), key), "ListAgents")
	assertAuthError(t, err, "expired")
}

// TestAuthScopeDeny scope 比对（issue #17 判据 2 的 RPC 半面）：
// read 键下发命令 403，read 查询放行；write 键下发命令放行。
func TestAuthScopeDeny(t *testing.T) {
	readAuth, readKey, _ := newAuthEnv(t, "read")
	if _, err := authenticateRPC(readAuth, withKey(context.Background(), readKey), "RunCommand"); err == nil {
		t.Fatal("read scope must be denied on RunCommand")
	} else {
		assertAuthError(t, err, "does not allow write")
	}
	if _, err := authenticateRPC(readAuth, withKey(context.Background(), readKey), "ListAgents"); err != nil {
		t.Fatalf("read scope must pass ListAgents: %v", err)
	}

	writeAuth, writeKey, _ := newAuthEnv(t, "write")
	if _, err := authenticateRPC(writeAuth, withKey(context.Background(), writeKey), "RunCommand"); err != nil {
		t.Fatalf("write scope must pass RunCommand: %v", err)
	}
}

// TestMethodRisk 方法风险级别口径：RunCommand = write，其余业务方法 = read。
func TestMethodRisk(t *testing.T) {
	if got := methodRisk("RunCommand"); got != riskWrite {
		t.Fatalf("RunCommand risk = %q, want write", got)
	}
	for _, m := range []string{"GetAgent", "ListAgents", "GetCommandAction", "GetRepository", "ListRepositoryTask", ""} {
		if got := methodRisk(m); got != riskRead {
			t.Fatalf("method %q risk = %q, want read", m, got)
		}
	}
}
