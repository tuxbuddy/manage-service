package conf

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/oekit/core/config"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写配置文件失败: %v", err)
	}
	return path
}

// 回归 #2：${DB_PASSWORD} 占位符必须展开（README/REDIS.md 承诺的写法）。
func TestInitExpandsEnvPlaceholder(t *testing.T) {
	t.Setenv("DB_PASSWORD", "real-db-secret")
	path := writeConfig(t, `
database:
  driver: "postgres"
  password: "${DB_PASSWORD}"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if got := GlobalConfig.Database.Password; got != "real-db-secret" {
		t.Fatalf("database.password = %q, want real-db-secret（占位符未展开）", got)
	}
}

// 回归 #2：未设置的环境变量引用原样保留，不被静默置空。
func TestInitKeepsUndefinedPlaceholder(t *testing.T) {
	t.Setenv("DB_PASSWORD", "")
	_ = os.Unsetenv("DB_PASSWORD")
	path := writeConfig(t, `
database:
  password: "${DB_PASSWORD}"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if got := GlobalConfig.Database.Password; got != "${DB_PASSWORD}" {
		t.Fatalf("database.password = %q, want 未展开的字面量 ${DB_PASSWORD}", got)
	}
}

// 回归 #2：DB_PASSWORD 短名（文档示例）必须能覆盖 database.password。
func TestInitDBPasswordShortNameOverrides(t *testing.T) {
	t.Setenv("DB_PASSWORD", "doc-alias-secret")
	path := writeConfig(t, `
database:
  password: "yaml-plain-secret"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if got := GlobalConfig.Database.Password; got != "doc-alias-secret" {
		t.Fatalf("database.password = %q, want doc-alias-secret（DB_PASSWORD 未生效）", got)
	}
}

// 回归 #2：下划线形态 DATABASE_PASSWORD（键名 replacer）也能覆盖。
func TestInitEnvKeyReplacerOverrides(t *testing.T) {
	t.Setenv("DATABASE_PASSWORD", "replacer-secret")
	path := writeConfig(t, `
database:
  password: "yaml-plain-secret"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if got := GlobalConfig.Database.Password; got != "replacer-secret" {
		t.Fatalf("database.password = %q, want replacer-secret", got)
	}
}

// 回归 #2：YAML 里没有的键也能从环境变量进来（viper.Unmarshal 不吃
// AutomaticEnv 的键，必须显式 BindEnv）。
func TestInitEnvOnlyKeyFromStruct(t *testing.T) {
	t.Setenv("DATABASE_SSL_MODE", "require")
	path := writeConfig(t, `
database:
  driver: "postgres"
  host: "localhost"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if got := GlobalConfig.Database.SSLMode; got != "require" {
		t.Fatalf("database.ssl_mode = %q, want require", got)
	}
}

// 回归 #2：REDIS_PASSWORD（REDIS.md 示例）覆盖 redis.password。
func TestInitRedisPasswordOverride(t *testing.T) {
	t.Setenv("REDIS_PASSWORD", "redis-secret")
	path := writeConfig(t, `
redis:
  host: "localhost"
  password: "${REDIS_PASSWORD}"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if got := GlobalConfig.Redis.Password; got != "redis-secret" {
		t.Fatalf("redis.password = %q, want redis-secret", got)
	}
}

// REDIS_SENTINEL_ADDRS / REDIS_MASTER_NAME 启用 Sentinel 故障转移模式。
func TestInitRedisSentinelEnv(t *testing.T) {
	t.Setenv("ENABLE_REDIS", "true")
	t.Setenv("REDIS_SENTINEL_ADDRS", "redis-0:26379, redis-1:26379,redis-2:26379")
	t.Setenv("REDIS_MASTER_NAME", "manage-master")
	path := writeConfig(t, "database:\n  driver: sqlite\n  db_name: ./data/app.db\n")
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	r := GlobalConfig.Redis
	if r == nil || !r.UseSentinel() {
		t.Fatalf("Redis sentinel not enabled: %+v", r)
	}
	if len(r.SentinelAddrs) != 3 || r.SentinelAddrs[1] != "redis-1:26379" || r.MasterName != "manage-master" {
		t.Fatalf("unexpected sentinel config: %+v", r)
	}
}

// $$ 等 shell 特殊语法不受展开影响。
func TestInitPreservesShellSpecialSyntax(t *testing.T) {
	path := writeConfig(t, `
database:
  password: "p$$w"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if got := GlobalConfig.Database.Password; got != "p$$w" {
		t.Fatalf("database.password = %q, want p$$w", got)
	}
}

// InitWithDefault 同样要走环境变量覆盖链（bootstrap 的兜底路径）。
func TestInitWithDefaultEnvOverride(t *testing.T) {
	// 隔离早前测试经 Init(path) 残留的 CONFIG_PATH（#133 fail-fast 会拒载已删的临时文件）。
	t.Setenv("CONFIG_PATH", "")
	t.Setenv("DB_PASSWORD", "default-path-secret")
	if err := InitWithDefault(); err != nil {
		t.Fatalf("InitWithDefault 失败: %v", err)
	}
	if got := GlobalConfig.Database.Password; got != "default-path-secret" {
		t.Fatalf("database.password = %q, want default-path-secret", got)
	}
	if got := GlobalConfig.Server.Port; got != 18080 {
		t.Fatalf("默认值应保留: server.port = %d, want 18080", got)
	}
}

func TestValidateProductionRejectsDefaults(t *testing.T) {
	cfg := &Config{Server: ServerConfig{Mode: "release"},
		Auth: AuthConfig{JWTSecret: "dev-only-manage-service-secret", AdminInitialPassword: "admin123"}}
	if err := validateProduction(cfg); err == nil {
		t.Fatal("release accepted development defaults")
	}
	cfg.Auth.JWTSecret = "real-secret"
	cfg.Auth.AdminInitialPassword = "real-pass"
	cfg.Agent.RegisterToken = "shared-token"
	if err := validateProduction(cfg); err != nil {
		t.Fatalf("valid release config rejected: %v", err)
	}
	cfg.Agent.HTTPListenAddr = ":18081"
	if err := validateProduction(cfg); err == nil {
		t.Fatal("release accepted agent listener without TLS")
	}
	cfg.Agent.TLSCertFile = "/cert.pem"
	cfg.Agent.TLSKeyFile = "/key.pem"
	if err := validateProduction(cfg); err != nil {
		t.Fatalf("tls config rejected: %v", err)
	}
}

// release + 仅一次性令牌（默认）：不再要求共享 AGENT_REGISTER_TOKEN（issue #2）；
// 显式回退共享令牌注册路径时必须配置它，禁止开放注册。
func TestValidateProductionOnetimeTokenOnly(t *testing.T) {
	base := &Config{Server: ServerConfig{Mode: "release"},
		Auth: AuthConfig{JWTSecret: "real-secret", AdminInitialPassword: "real-pass"}}
	base.Agent.OnetimeTokenOnly = true
	if err := validateProduction(base); err != nil {
		t.Fatalf("release + onetime-only without shared token rejected: %v", err)
	}
	base.Agent.RegisterToken = "legacy-shared"
	if err := validateProduction(base); err != nil {
		t.Fatalf("release + onetime-only with shared token rejected: %v", err)
	}
	base.Agent.RegisterToken = ""
	base.Agent.OnetimeTokenOnly = false
	if err := validateProduction(base); err == nil {
		t.Fatal("release + shared path without AGENT_REGISTER_TOKEN accepted")
	}
}

// OnetimeTokenOnly 默认值：release 开、debug 关；AGENT_ONETIME_TOKEN_ONLY 显式覆盖。
func TestLoadOnetimeTokenOnlyDefaultByMode(t *testing.T) {
	t.Setenv("CONFIG_PATH", "")
	_ = os.Unsetenv("AGENT_ONETIME_TOKEN_ONLY")
	_ = os.Unsetenv("AGENT_REGISTER_TOKEN")
	t.Setenv("SERVER_MODE", "release")
	t.Setenv("AUTH_JWT_SECRET", "test-release-secret")
	t.Setenv("ADMIN_INITIAL_PASSWORD", "test-release-pass")
	if err := Init(); err != nil {
		t.Fatalf("release init: %v", err)
	}
	if !GlobalConfig.Agent.OnetimeTokenOnly {
		t.Fatal("release mode should default to one-time-token-only registration")
	}
	t.Setenv("SERVER_MODE", "debug")
	if err := Init(); err != nil {
		t.Fatalf("debug init: %v", err)
	}
	if GlobalConfig.Agent.OnetimeTokenOnly {
		t.Fatal("debug mode should keep shared/open registration default")
	}
	// 显式关闭：release 下回退共享令牌路径，但未配置共享令牌必须拒绝启动。
	t.Setenv("SERVER_MODE", "release")
	t.Setenv("AGENT_ONETIME_TOKEN_ONLY", "false")
	if err := Init(); err == nil {
		t.Fatal("release + shared path without AGENT_REGISTER_TOKEN should fail to start")
	}
	t.Setenv("AGENT_REGISTER_TOKEN", "legacy-shared")
	if err := Init(); err != nil {
		t.Fatalf("release + shared path with token: %v", err)
	}
	if GlobalConfig.Agent.OnetimeTokenOnly {
		t.Fatal("AGENT_ONETIME_TOKEN_ONLY=false must override the release default")
	}
	// 显式开启：release 下共享令牌可选（仅存量 agent 端点）。
	t.Setenv("AGENT_ONETIME_TOKEN_ONLY", "true")
	t.Setenv("AGENT_REGISTER_TOKEN", "")
	if err := Init(); err != nil {
		t.Fatalf("release + onetime-only with empty shared token: %v", err)
	}
	if !GlobalConfig.Agent.OnetimeTokenOnly {
		t.Fatal("AGENT_ONETIME_TOKEN_ONLY=true must be honored")
	}
}

// Cookie 会话（issue #3 / manage-frontend#3）：默认关闭；YAML cookie 块与
// env 均可开启，csrf_enabled 未配置时缺省 true，豁免清单支持 CSV 覆盖。
func TestLoadAuthCookieConfig(t *testing.T) {
	t.Setenv("CONFIG_PATH", "")
	_ = os.Unsetenv("AUTH_COOKIE_ENABLED")
	_ = os.Unsetenv("AUTH_COOKIE_SECURE")
	_ = os.Unsetenv("AUTH_COOKIE_SAMESITE")
	_ = os.Unsetenv("AUTH_COOKIE_IDLE_MINUTES")
	_ = os.Unsetenv("AUTH_COOKIE_MAX_HOURS")
	_ = os.Unsetenv("AUTH_COOKIE_CSRF_ENABLED")
	_ = os.Unsetenv("AUTH_COOKIE_CSRF_EXEMPT")
	t.Setenv("DB_DRIVER", "sqlite")
	if err := Init(); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	cookie := GlobalConfig.Auth.Cookie
	if cookie.Enabled {
		t.Fatal("cookie sessions must default to disabled (storage 兼容)")
	}
	if cookie.SecureMode != "auto" || cookie.SameSite != "lax" {
		t.Fatalf("cookie defaults = %q/%q, want auto/lax", cookie.SecureMode, cookie.SameSite)
	}
	if cookie.IdleMinutes != 30 || cookie.MaxHours != 12 {
		t.Fatalf("cookie ttl defaults = %d/%d, want 30min/12h", cookie.IdleMinutes, cookie.MaxHours)
	}
	if !cookie.CSRFEnabled {
		t.Fatal("csrf double-submit must default to enabled")
	}
	if len(cookie.CSRFExemptPaths) != 1 || cookie.CSRFExemptPaths[0] != "/api/v1/auth/login" {
		t.Fatalf("csrf exempt default = %v, want [login]", cookie.CSRFExemptPaths)
	}

	// YAML 开启 + 覆盖参数（csrf_enabled 三态：显式 false）。
	path := writeConfig(t, `
auth:
  cookie:
    enabled: true
    secure: "always"
    same_site: "strict"
    idle_minutes: 15
    max_hours: 6
    csrf_enabled: false
    csrf_exempt_paths: ["/api/v1/auth/login", "/api/v1/custom-write"]
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init(yaml) 失败: %v", err)
	}
	cookie = GlobalConfig.Auth.Cookie
	if !cookie.Enabled || cookie.SecureMode != "always" || cookie.SameSite != "strict" ||
		cookie.IdleMinutes != 15 || cookie.MaxHours != 6 || cookie.CSRFEnabled {
		t.Fatalf("yaml cookie config not applied: %+v", cookie)
	}
	if len(cookie.CSRFExemptPaths) != 2 {
		t.Fatalf("yaml csrf exempt paths = %v, want 2 entries", cookie.CSRFExemptPaths)
	}

	// env 覆盖 YAML：AUTH_COOKIE_CSRF_EXEMPT（CSV）与 AUTH_COOKIE_SECURE。
	t.Setenv("AUTH_COOKIE_SECURE", "never")
	t.Setenv("AUTH_COOKIE_CSRF_EXEMPT", "/api/v1/auth/login,/api/v1/auth/logout")
	if err := Init(path); err != nil {
		t.Fatalf("Init(env) 失败: %v", err)
	}
	cookie = GlobalConfig.Auth.Cookie
	if cookie.SecureMode != "never" {
		t.Fatalf("env secure override = %q, want never", cookie.SecureMode)
	}
	if len(cookie.CSRFExemptPaths) != 2 || cookie.CSRFExemptPaths[1] != "/api/v1/auth/logout" {
		t.Fatalf("env csrf exempt = %v, want login+logout", cookie.CSRFExemptPaths)
	}
}

// AGENT_TOKEN_TTL_HOURS（issue #34）：YAML 缺省接线、env 覆盖、显式 0 = 关闭。
func TestLoadAgentTokenTTLHours(t *testing.T) {
	_ = os.Unsetenv("AGENT_TOKEN_TTL_HOURS")
	path := writeConfig(t, `
agent:
  token_ttl_hours: 24
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init(yaml) 失败: %v", err)
	}
	if GlobalConfig.Agent.TokenTTLHours != 24 {
		t.Fatalf("yaml token_ttl_hours = %d, want 24", GlobalConfig.Agent.TokenTTLHours)
	}

	t.Setenv("AGENT_TOKEN_TTL_HOURS", "72")
	if err := Init(path); err != nil {
		t.Fatalf("Init(env) 失败: %v", err)
	}
	if GlobalConfig.Agent.TokenTTLHours != 72 {
		t.Fatalf("env AGENT_TOKEN_TTL_HOURS = %d, want 72", GlobalConfig.Agent.TokenTTLHours)
	}

	// 显式 0 = 关闭令牌过期（覆盖 YAML 缺省）。
	t.Setenv("AGENT_TOKEN_TTL_HOURS", "0")
	if err := Init(path); err != nil {
		t.Fatalf("Init(env=0) 失败: %v", err)
	}
	if GlobalConfig.Agent.TokenTTLHours != 0 {
		t.Fatalf("env 0 must disable token TTL, got %d", GlobalConfig.Agent.TokenTTLHours)
	}
}

// OTel 语义导出（issue #39）：**缺省关闭**（Enabled=false，零行为变化）；
// OTEL_EXPORT_* env 显式开启并覆盖参数，缺省值齐全。
func TestLoadOTelExportConfig(t *testing.T) {
	t.Setenv("CONFIG_PATH", "")
	_ = os.Unsetenv("OTEL_EXPORT_ENABLED")
	_ = os.Unsetenv("OTEL_EXPORT_ENDPOINT")
	_ = os.Unsetenv("OTEL_EXPORT_INTERVAL_SEC")
	_ = os.Unsetenv("OTEL_EXPORT_BATCH_SIZE")
	_ = os.Unsetenv("OTEL_EXPORT_QUEUE_SIZE")
	_ = os.Unsetenv("OTEL_EXPORT_TIMEOUT_SEC")
	if err := Init(); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if GlobalConfig.OTelExport.Enabled {
		t.Fatal("OTel 导出缺省必须关闭（开关缺省 OFF，零行为变化）")
	}
	if GlobalConfig.OTelExport.Endpoint != "http://127.0.0.1:4318" {
		t.Fatalf("endpoint 缺省 = %q, want http://127.0.0.1:4318",
			GlobalConfig.OTelExport.Endpoint)
	}
	if GlobalConfig.OTelExport.IntervalSec != 30 ||
		GlobalConfig.OTelExport.BatchSize != 500 ||
		GlobalConfig.OTelExport.QueueSize != 8 ||
		GlobalConfig.OTelExport.TimeoutSec != 10 {
		t.Fatalf("缺省参数 = %+v, want 30/500/8/10", GlobalConfig.OTelExport)
	}

	t.Setenv("OTEL_EXPORT_ENABLED", "true")
	t.Setenv("OTEL_EXPORT_ENDPOINT", "http://collector:4318")
	t.Setenv("OTEL_EXPORT_INTERVAL_SEC", "15")
	t.Setenv("OTEL_EXPORT_QUEUE_SIZE", "2")
	if err := Init(); err != nil {
		t.Fatalf("Init(开启) 失败: %v", err)
	}
	cfg := GlobalConfig.OTelExport
	if !cfg.Enabled || cfg.Endpoint != "http://collector:4318" ||
		cfg.IntervalSec != 15 || cfg.QueueSize != 2 {
		t.Fatalf("env 覆盖未生效: %+v", cfg)
	}

	t.Setenv("OTEL_EXPORT_ENABLED", "false")
	if err := Init(); err != nil {
		t.Fatalf("Init(关闭) 失败: %v", err)
	}
	if GlobalConfig.OTelExport.Enabled {
		t.Fatal("OTEL_EXPORT_ENABLED=false 必须生效")
	}
}

// TestLoadAuthOIDCConfig OIDC 配置 YAML 兜底 + env 覆盖（此前仅 env 接线，
// YAML auth.oidc 段会被静默忽略）。ClientSecret 仅 env（yaml:"-"）。
func TestLoadAuthOIDCConfig(t *testing.T) {
	t.Setenv("CONFIG_PATH", "")
	for _, k := range []string{
		"AUTH_OIDC_ENABLED", "AUTH_OIDC_ISSUER_URL", "AUTH_OIDC_CLIENT_ID",
		"AUTH_OIDC_CLIENT_SECRET", "AUTH_OIDC_REDIRECT_URL", "AUTH_OIDC_PUBLIC_ORIGINS",
		"AUTH_OIDC_SCOPES", "AUTH_OIDC_EMAIL_CLAIM", "AUTH_OIDC_LINK_BY_EMAIL",
		"AUTH_OIDC_LOGIN_REDIRECT", "AUTH_OIDC_POST_LOGOUT_REDIRECT",
	} {
		_ = os.Unsetenv(k)
	}
	t.Setenv("DB_DRIVER", "sqlite")
	if err := Init(); err != nil {
		t.Fatalf("Init default: %v", err)
	}
	def := GlobalConfig.Auth.OIDC
	if def.Enabled || def.IssuerURL != "" || def.ClientID != "" || len(def.PublicOrigins) != 0 {
		t.Fatalf("OIDC must default to disabled/empty: %+v", def)
	}
	if len(def.Scopes) != 3 || def.Scopes[0] != "openid" || def.EmailClaim != "email" ||
		def.LoginRedirectURL != "/manage/workbench" || def.LinkByEmail {
		t.Fatalf("OIDC defaults wrong: %+v", def)
	}

	path := writeConfig(t, `
auth:
  oidc:
    enabled: true
    issuer_url: "https://zeus.example"
    client_id: "tuxbuddy-manage"
    redirect_url: "https://console.example/api/v1/auth/oidc/callback"
    public_origins: ["https://console.example", "http://10.0.0.1:8080"]
    scopes: ["openid", "profile"]
    email_claim: "preferred_username"
    link_by_email: true
    login_redirect: "/manage/projects"
    post_logout_redirect: "https://console.example/api/v1/auth/oidc/logout/callback"
`)
	if err := Init(path); err != nil {
		t.Fatalf("Init(yaml): %v", err)
	}
	got := GlobalConfig.Auth.OIDC
	if !got.Enabled || got.IssuerURL != "https://zeus.example" || got.ClientID != "tuxbuddy-manage" ||
		got.RedirectURL != "https://console.example/api/v1/auth/oidc/callback" ||
		len(got.PublicOrigins) != 2 || got.PublicOrigins[1] != "http://10.0.0.1:8080" ||
		len(got.Scopes) != 2 || got.Scopes[1] != "profile" ||
		got.EmailClaim != "preferred_username" || !got.LinkByEmail ||
		got.LoginRedirectURL != "/manage/projects" ||
		got.PostLogoutRedirectURL != "https://console.example/api/v1/auth/oidc/logout/callback" {
		t.Fatalf("yaml OIDC config not applied: %+v", got)
	}
	if got.ClientSecret != "" {
		t.Fatalf("client_secret must not be read from YAML: %q", got.ClientSecret)
	}

	// env 覆盖 YAML。
	t.Setenv("AUTH_OIDC_ENABLED", "false")
	t.Setenv("AUTH_OIDC_ISSUER_URL", "https://env-zeus.example")
	t.Setenv("AUTH_OIDC_CLIENT_SECRET", "env-secret")
	t.Setenv("AUTH_OIDC_PUBLIC_ORIGINS", "https://a.example,https://b.example")
	t.Setenv("AUTH_OIDC_LINK_BY_EMAIL", "false")
	t.Setenv("AUTH_OIDC_LOGIN_REDIRECT", "/")
	if err := Init(path); err != nil {
		t.Fatalf("Init(env): %v", err)
	}
	got = GlobalConfig.Auth.OIDC
	if got.Enabled || got.IssuerURL != "https://env-zeus.example" || got.ClientSecret != "env-secret" ||
		len(got.PublicOrigins) != 2 || got.PublicOrigins[0] != "https://a.example" ||
		got.LinkByEmail || got.LoginRedirectURL != "/" {
		t.Fatalf("env OIDC override wrong: %+v", got)
	}
}

// etc/ 约定：未设 CONFIG_PATH 时由 oekit LoadBootstrap 按 CONFIG_ENV（缺省
// local）读取 etc/config.yaml 或 etc/config-{env}.yaml；候选缺失继续纯 env
// 启动，env 仍优先于 YAML，文件存在但解析失败则启动即报错。
func TestLoadEtcConvention(t *testing.T) {
	t.Setenv("CONFIG_PATH", "")
	t.Setenv("DB_NAME", "")
	t.Setenv("SERVER_PORT", "")
	t.Setenv("CONFIG_ENV", "missing-env")
	t.Setenv("SERVER_PORT", "18181")
	chdirForConfTest(t, t.TempDir())

	// 所有候选文件缺失：视为可选，继续纯 env 启动。
	if err := Init(); err != nil {
		t.Fatalf("Init(missing etc) 失败: %v", err)
	}
	if GlobalConfig.Server.Port != 18181 {
		t.Fatalf("env-only port = %d, want 18181", GlobalConfig.Server.Port)
	}

	// 准备 etc/config.yaml 与 etc/config-prod.yaml：LoadBootstrap 优先 config.yaml。
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeEtcFile(t, dir, "config.yaml", "server:\n  port: 19090\ndatabase:\n  db_name: from-config\n")
	writeEtcFile(t, dir, "config-prod.yaml", "server:\n  port: 19091\ndatabase:\n  db_name: from-prod\n")
	chdirForConfTest(t, dir)
	t.Setenv("SERVER_PORT", "")
	t.Setenv("CONFIG_ENV", "prod")

	if err := Init(); err != nil {
		t.Fatalf("Init(etc/config.yaml) 失败: %v", err)
	}
	if GlobalConfig.Server.Port != 19090 || GlobalConfig.Database.DBName != "from-config" {
		t.Fatalf("etc/config.yaml 未生效: port=%d db=%q",
			GlobalConfig.Server.Port, GlobalConfig.Database.DBName)
	}

	// 无 etc/config.yaml 时回落 etc/config-{env}.yaml。
	if err := os.Remove(filepath.Join(dir, "etc", "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := Init(); err != nil {
		t.Fatalf("Init(etc/config-prod.yaml) 失败: %v", err)
	}
	if GlobalConfig.Server.Port != 19091 || GlobalConfig.Database.DBName != "from-prod" {
		t.Fatalf("etc/config-prod.yaml 未生效: port=%d db=%q",
			GlobalConfig.Server.Port, GlobalConfig.Database.DBName)
	}

	// env 覆盖 YAML。
	t.Setenv("SERVER_PORT", "19099")
	if err := Init(); err != nil {
		t.Fatalf("Init(env override) 失败: %v", err)
	}
	if GlobalConfig.Server.Port != 19099 || GlobalConfig.Database.DBName != "from-prod" {
		t.Fatalf("env 未覆盖 YAML: port=%d db=%q",
			GlobalConfig.Server.Port, GlobalConfig.Database.DBName)
	}

	// 文件存在但内容非法：启动即报错，不静默降级。
	writeEtcFile(t, dir, "config-bad.yaml", "server:\n  port: [\n")
	t.Setenv("CONFIG_ENV", "bad")
	if err := Init(); err == nil {
		t.Fatal("非法 etc/config-bad.yaml 应返回错误")
	}
}

func writeEtcFile(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "etc", name), []byte(content), 0o644); err != nil {
		t.Fatalf("写 etc/%s 失败: %v", name, err)
	}
}

func chdirForConfTest(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}

// issue #133：显式 CONFIG_PATH 指向不存在文件必须启动即报错（fail-fast），
// 不允许静默降级为 env/默认值；未设置 CONFIG_PATH 时 etc/ 约定仍允许可选缺失。
func TestLoadExplicitConfigPathMissingFailsFast(t *testing.T) {
	chdirForConfTest(t, t.TempDir())
	t.Setenv("CONFIG_PATH", filepath.Join(t.TempDir(), "not-exist.yaml"))
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("APP_NAME", "manage-service")
	if err := Init(); err == nil {
		t.Fatal("显式 CONFIG_PATH 指向不存在文件应报错")
	} else if !strings.Contains(err.Error(), "CONFIG_PATH") {
		t.Fatalf("错误信息应指明 CONFIG_PATH: %v", err)
	}
}

func TestLoadUnsetConfigPathMissingOptional(t *testing.T) {
	chdirForConfTest(t, t.TempDir())
	t.Setenv("CONFIG_PATH", "")
	t.Setenv("CONFIG_ENV", "missing-env")
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("APP_NAME", "manage-service")
	if err := Init(); err != nil {
		t.Fatalf("未设 CONFIG_PATH 且候选文件缺失应视为可选: %v", err)
	}
}

// issue #127：fileConfig 已覆盖随仓分发的配置键，Load 开启 WithStrict()
// 后，etc/config.yaml 与 etc/config.yaml.example 必须能整文件通过
// （未知键直接拒载，拼错的键不再静默失效）。
func TestStrictLoadShippedConfigFiles(t *testing.T) {
	for _, name := range []string{"config.yaml", "config.yaml.example"} {
		p := filepath.Join("..", "..", "etc", name)
		var fc fileConfig
		if err := config.LoadFile(p, &fc, config.WithStrict()); err != nil {
			t.Fatalf("strict 加载 etc/%s 失败: %v", name, err)
		}
	}
}

// issue #127：YAML-only（不设对应 env）下发的 server.mode / read_timeout /
// write_timeout 与 log.* 必须实际生效；env 仍优先于 YAML。
func TestLoadYAMLServerModeAndLogRotation(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeEtcFile(t, dir, "config.yaml", `server:
  host: "0.0.0.0"
  port: 18080
  mode: release
  read_timeout: 240
  write_timeout: 360
database:
  driver: sqlite
  db_name: ./data/app.db
log:
  level: info
  filename: ./data/logs/app.log
  max_size: 200
  max_backups: 20
  max_age: 60
  compress: false
app:
  name: manage-service
auth:
  jwt_secret: strict-test-secret
  admin_initial_password: strict-test-pass
agent:
  onetime_token_only: true
`)
	chdirForConfTest(t, dir)
	t.Setenv("CONFIG_PATH", "")
	t.Setenv("CONFIG_ENV", "local")
	for _, k := range []string{"SERVER_MODE", "SERVER_READ_TIMEOUT", "SERVER_WRITE_TIMEOUT",
		"LOG_FILENAME", "LOG_MAX_SIZE", "LOG_MAX_BACKUPS", "LOG_MAX_AGE", "LOG_LEVEL"} {
		t.Setenv(k, "")
	}
	if err := Init(); err != nil {
		t.Fatalf("Init(YAML-only) 失败: %v", err)
	}
	if GlobalConfig.Server.Mode != "release" {
		t.Fatalf("YAML server.mode 未生效: %q", GlobalConfig.Server.Mode)
	}
	if GlobalConfig.Server.ReadTimeout != 240 || GlobalConfig.Server.WriteTimeout != 360 {
		t.Fatalf("YAML server 超时未生效: read=%d write=%d",
			GlobalConfig.Server.ReadTimeout, GlobalConfig.Server.WriteTimeout)
	}
	if GlobalConfig.Log.Filename != "./data/logs/app.log" ||
		GlobalConfig.Log.MaxSize != 200 || GlobalConfig.Log.MaxBackups != 20 ||
		GlobalConfig.Log.MaxAge != 60 || GlobalConfig.Log.Compress {
		t.Fatalf("YAML log.* 未生效: %+v", GlobalConfig.Log)
	}
	// YAML mode=release 时 OnetimeTokenOnly 推导与安全校验联动。
	if !GlobalConfig.Agent.OnetimeTokenOnly {
		t.Fatal("YAML mode=release 应推导 OnetimeTokenOnly=true")
	}

	// env 仍优先于 YAML。
	t.Setenv("SERVER_MODE", "debug")
	t.Setenv("LOG_MAX_SIZE", "111")
	if err := Init(); err != nil {
		t.Fatalf("Init(env override) 失败: %v", err)
	}
	if GlobalConfig.Server.Mode != "debug" || GlobalConfig.Log.MaxSize != 111 {
		t.Fatalf("env 未覆盖 YAML: mode=%q max_size=%d",
			GlobalConfig.Server.Mode, GlobalConfig.Log.MaxSize)
	}
}

// issue #127 同族：VULN_REMEDIATION_ENABLED 此前在 Load 中漏接线，开关恒为
// false；接线后 env 与 YAML 都要能驱动它。
func TestLoadVulnRemediationEnabledWiring(t *testing.T) {
	dir := t.TempDir()
	chdirForConfTest(t, dir)
	t.Setenv("CONFIG_PATH", "")
	t.Setenv("CONFIG_ENV", "missing-env")
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("APP_NAME", "manage-service")
	t.Setenv("VULN_REMEDIATION_ENABLED", "")
	if err := Init(); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if GlobalConfig.Vuln.RemediationEnabled {
		t.Fatal("未开启时 RemediationEnabled 应为 false")
	}
	t.Setenv("VULN_REMEDIATION_ENABLED", "true")
	if err := Init(); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if !GlobalConfig.Vuln.RemediationEnabled {
		t.Fatal("VULN_REMEDIATION_ENABLED=true 未生效")
	}
}

// ---- YAML 缺省层「0 值二义」回归 ----

// loadYAMLOnly 以给定 etc/config.yaml（纯 YAML，相关 env 全部清空）加载。
func loadYAMLOnly(t *testing.T, yaml string) *Config {
	t.Helper()
	for _, k := range []string{
		"METRIC_RETENTION_HOURS", "METRIC_RAW_RETENTION_HOURS", "METRIC_PURGE_ROLLED_UP_RAW",
		"AUDIT_RETENTION_DAYS", "PLUGIN_DATA_RETENTION_HOURS",
		"REPOSITORY_REVISION_KEEP",
		"AUTH_LOGIN_LOCKOUT_THRESHOLD", "AUTH_LOGIN_LOCKOUT_WINDOW_MIN",
		"AUTH_LOGIN_LOCKOUT_DURATION_MIN", "AUTH_TOKEN_TTL_HOURS",
	} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeEtcFile(t, dir, "config.yaml", yaml)
	chdirForConfTest(t, dir)
	t.Setenv("CONFIG_PATH", "")
	t.Setenv("CONFIG_ENV", "local")
	if err := Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return GlobalConfig
}

const yamlOnlyBase = `database:
  driver: sqlite
  db_name: ./data/app.db
app:
  name: manage-service
`

// 键缺失时硬缺省必须保留。旧实现用 `>= 0` 判断「已设置」：键缺失解出
// 的 0 也满足条件，任何不带这两个键的 YAML 都会把缺省静默覆盖成 0——
// metric.raw_retention_hours 文档缺省 48，现网只要带 YAML 就变成
// 「0 = 禁用分层」。
func TestYAMLAbsentZeroMeaningfulKeysKeepDefaults(t *testing.T) {
	cfg := loadYAMLOnly(t, yamlOnlyBase)
	if cfg.Metric.RawRetentionHours != 48 {
		t.Fatalf("metric.raw_retention_hours 缺省 = %d, want 48", cfg.Metric.RawRetentionHours)
	}
	if cfg.Repository.RevisionKeep != 10 {
		t.Fatalf("repository.revision_keep 缺省 = %d, want 10", cfg.Repository.RevisionKeep)
	}
	if cfg.Metric.RetentionHours != 720 || cfg.Audit.RetentionDays != 180 ||
		cfg.PluginData.RetentionHours != 168 {
		t.Fatalf("保留期缺省被改写: metric=%d audit=%d plugin_data=%d",
			cfg.Metric.RetentionHours, cfg.Audit.RetentionDays, cfg.PluginData.RetentionHours)
	}
}

// 显式 0 必须生效：这些键的 0 是有文档语义的合法值（不自动清理 / 关闭
// 回收 / 禁用分层）。旧实现用 `!= 0` / `> 0` 判断「已设置」，YAML 写 0
// 等同没写。
func TestYAMLExplicitZeroIsHonored(t *testing.T) {
	cfg := loadYAMLOnly(t, yamlOnlyBase+`metric:
  retention_hours: 0
  raw_retention_hours: 0
audit:
  retention_days: 0
plugin_data:
  retention_hours: 0
repository:
  revision_keep: 0
`)
	if cfg.Metric.RetentionHours != 0 || cfg.Metric.RawRetentionHours != 0 ||
		cfg.Audit.RetentionDays != 0 || cfg.PluginData.RetentionHours != 0 ||
		cfg.Repository.RevisionKeep != 0 {
		t.Fatalf("显式 0 未生效: metric=%d raw=%d audit=%d plugin_data=%d revision_keep=%d",
			cfg.Metric.RetentionHours, cfg.Metric.RawRetentionHours,
			cfg.Audit.RetentionDays, cfg.PluginData.RetentionHours, cfg.Repository.RevisionKeep)
	}
}

// 非零值照常生效（三态化不改变正常路径）。
func TestYAMLNonZeroRetentionValues(t *testing.T) {
	cfg := loadYAMLOnly(t, yamlOnlyBase+`metric:
  retention_hours: 100
  raw_retention_hours: 24
audit:
  retention_days: 30
plugin_data:
  retention_hours: 72
repository:
  revision_keep: 3
`)
	if cfg.Metric.RetentionHours != 100 || cfg.Metric.RawRetentionHours != 24 ||
		cfg.Audit.RetentionDays != 30 || cfg.PluginData.RetentionHours != 72 ||
		cfg.Repository.RevisionKeep != 3 {
		t.Fatalf("非零值未生效: metric=%d raw=%d audit=%d plugin_data=%d revision_keep=%d",
			cfg.Metric.RetentionHours, cfg.Metric.RawRetentionHours,
			cfg.Audit.RetentionDays, cfg.PluginData.RetentionHours, cfg.Repository.RevisionKeep)
	}
}

// auth.login_lockout_* 不得依赖同文件是否写了 token_ttl_hours：旧实现把
// 三个锁定参数的映射嵌在 `if TokenTTLHours > 0` 里，缺省 token_ttl_hours
// 时它们被静默忽略。
func TestYAMLLoginLockoutIndependentOfTokenTTL(t *testing.T) {
	cfg := loadYAMLOnly(t, yamlOnlyBase+`auth:
  login_lockout_threshold: 7
  login_lockout_window_minutes: 5
  login_lockout_duration_minutes: 2
`)
	if cfg.Auth.TokenTTLHours != 24 {
		t.Fatalf("token_ttl_hours 缺省 = %d, want 24", cfg.Auth.TokenTTLHours)
	}
	if cfg.Auth.LoginLockoutThreshold != 7 || cfg.Auth.LoginLockoutWindowMinutes != 5 ||
		cfg.Auth.LoginLockoutDurationMinutes != 2 {
		t.Fatalf("login_lockout_* 被静默忽略: threshold=%d window=%d duration=%d",
			cfg.Auth.LoginLockoutThreshold, cfg.Auth.LoginLockoutWindowMinutes,
			cfg.Auth.LoginLockoutDurationMinutes)
	}
}

// env 仍优先于 YAML（含 YAML 写了显式 0 的场合）。
func TestEnvOverridesYAMLZeroMeaningful(t *testing.T) {
	loadYAMLOnly(t, yamlOnlyBase+"metric:\n  raw_retention_hours: 0\n")
	t.Setenv("METRIC_RAW_RETENTION_HOURS", "12")
	if err := Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if GlobalConfig.Metric.RawRetentionHours != 12 {
		t.Fatalf("env 未覆盖 YAML 显式 0: %d, want 12", GlobalConfig.Metric.RawRetentionHours)
	}
}

// Load 可重入：先加载打开 cookie/OIDC 的 YAML，再加载不含这些键的 YAML，
// 第二次必须回到硬缺省（关闭），不得渗透上一次的值。
func TestLoadIsReentrant(t *testing.T) {
	first := loadYAMLOnly(t, yamlOnlyBase+"auth:\n  cookie:\n    enabled: true\n  oidc:\n    enabled: true\n")
	if !first.Auth.Cookie.Enabled || !first.Auth.OIDC.Enabled {
		t.Fatal("前置：第一份 YAML 应打开 cookie/OIDC")
	}
	second := loadYAMLOnly(t, yamlOnlyBase)
	if second.Auth.Cookie.Enabled || second.Auth.OIDC.Enabled {
		t.Fatalf("上一次 Load 的值渗透到下一次: cookie=%v oidc=%v",
			second.Auth.Cookie.Enabled, second.Auth.OIDC.Enabled)
	}
}

// ---- 本地 YAML 键面与 Config 声明一致（fileConfig ⊇ Config yaml 键）----

// yamlKeyPaths 递归收集结构体 yaml 标签定义的键路径（a.b.c）。yaml:"-" 跳过；
// 其他包的类型（time.Time 等）、切片、map、标量视为叶子。
// confPkgPath 本包路径：本包定义的命名结构体（ServerConfig 等）与匿名
// 结构体都要递归；其他包的类型（time.Time 等）视为叶子。
const confPkgPath = "github.com/tuxbuddy/manage-service/internal/conf"

func yamlKeyPaths(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	var walk func(t reflect.Type, prefix string)
	walk = func(t reflect.Type, prefix string) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag := strings.Split(f.Tag.Get("yaml"), ",")[0]
			if tag == "-" {
				continue
			}
			if tag == "" {
				tag = strings.ToLower(f.Name)
			}
			path := prefix + tag
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct && (ft.PkgPath() == "" || ft.PkgPath() == confPkgPath) {
				walk(ft, path+".")
				continue
			}
			out[path] = true
		}
	}
	walk(t, "")
	return out
}

// TestFileConfigCoversConfigYAMLKeys 本地 YAML 键面守护：Config 对外声明的
// 每个 yaml 键（远程 dataId schema 与文档的键面）都必须被 fileConfig 接受。
// Load 已开启 WithStrict()——缺了就是「文档说能配、本地一配启动失败」。
// 修复前缺 74 个键（alert/diagnosis/verify/terminal/event/tracing/security/
// otel_export/bpf_telemetry 等整段只能走 env）。
func TestFileConfigCoversConfigYAMLKeys(t *testing.T) {
	want := yamlKeyPaths(reflect.TypeOf(Config{}))
	got := yamlKeyPaths(reflect.TypeOf(fileConfig{}))
	var missing []string
	for k := range want {
		if !got[k] {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("Config 声明了 yaml 标签、但本地 YAML 加载器（fileConfig）不认 %d 个键"+
			"（严格模式下写了即启动失败）：\n  %s\n→ 在 fileConfig 补同名字段并在 Load 接线；"+
			"确属只走 env 的键，把 Config 字段标成 yaml:\"-\" 并注明原因",
			len(missing), strings.Join(missing, "\n  "))
	}
	if len(want) < 180 {
		t.Fatalf("Config yaml 键数 = %d，异常缩水（守护测试自身失效）", len(want))
	}
}

// unsetEnvForTest 临时移除环境变量（t.Cleanup 恢复原值）。布尔开关的「未
// 设置」只能靠真正 unset 表达——设成空串在部分读取路径上并不等价。
func unsetEnvForTest(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		k := k
		if v, set := os.LookupEnv(k); set {
			t.Cleanup(func() { _ = os.Setenv(k, v) })
		} else {
			t.Cleanup(func() { _ = os.Unsetenv(k) })
		}
		_ = os.Unsetenv(k)
	}
}

// parityEnvKeys 后补段落对应的 env 键（YAML-only 用例必须全部清空）。
var parityEnvKeys = []string{
	"APP_VERSION", "DB_MAX_OPEN_CONNS", "DB_SSL_MODE", "DATABASE_SSL_MODE", "SSL_MODE", "REDIS_DB",
	"REDIS_SENTINEL_ADDRS", "REDIS_MASTER_NAME",
	"AGENT_TCP_REQUIRE_CERT", "AGENT_TOKEN_CACHE_TTL_SEC", "AGENT_HTTP_MAX_BODY_BYTES",
	"AUTH_SESSION_TOUCH_INTERVAL_SEC",
	"ARTIFACT_RETENTION_HOURS", "ARTIFACT_UPLOAD_GRACE_HOURS",
	"RELEASE_DIR", "RELEASE_MAX_ARTIFACT_BYTES", "RELEASE_MAX_MANIFEST_BYTES",
	"TERMINAL_LONG_POLL_ENABLED", "TERMINAL_RETENTION_DAYS", "TERMINAL_IDLE_TIMEOUT_MIN",
	"TERMINAL_LEGACY_AUTHZ", "METRICS_TOKEN",
	"BPF_HISTORY_WINDOW_HOURS", "BPF_RETENTION_HOURS", "BPF_MAX_ITEMS_PER_PAYLOAD",
	"BPF_ROLLUP_ENABLED", "BPF_ROLLUP_1M_RETENTION_HOURS", "BPF_ROLLUP_5M_RETENTION_HOURS",
	"BPF_ROLLUP_1H_RETENTION_HOURS",
	"EVENT_DISPATCH_INTERVAL_SEC", "EVENT_MAX_ATTEMPTS", "EVENT_RETRY_BASE_SEC",
	"EVENT_WEBHOOK_TIMEOUT_SEC", "EVENT_AGENT_WATCH_INTERVAL_SEC", "EVENT_TASK_WATCH_INTERVAL_SEC",
	"IDEMPOTENCY_RETENTION_HOURS", "COORDINATION_ENABLED",
	"VERIFY_WORKER_INTERVAL_SEC", "VERIFY_BASELINE_WINDOW_SEC", "VERIFY_WINDOW_SEC", "VERIFY_AFTER_SEC",
	"CORS_ALLOW_ORIGINS", "SECURITY_HEADERS_ENABLED", "SECURITY_CSP_MODE", "SECURITY_HSTS_ENABLED",
	"TRACING_ENDPOINT", "TRACING_PROTOCOL", "TRACING_INSECURE", "TRACING_SAMPLE_RATE",
	"OTEL_EXPORT_ENABLED", "OTEL_EXPORT_ENDPOINT", "OTEL_EXPORT_INTERVAL_SEC",
	"OTEL_EXPORT_BATCH_SIZE", "OTEL_EXPORT_QUEUE_SIZE", "OTEL_EXPORT_TIMEOUT_SEC",
	"AI_ATTACHMENT_DIR", "AI_MAX_ATTACHMENT_BYTES", "AI_MAX_ATTACHMENTS",
	"AI_ATTACHMENT_TEXT_BYTES", "AI_ATTACHMENT_TTL_HOURS",
	"DIAGNOSIS_DEFAULT_DURATION_SEC", "DIAGNOSIS_MAX_DURATION_SEC", "DIAGNOSIS_MAX_EVIDENCE_BYTES",
	"DIAGNOSIS_RESULT_TTL_HOURS", "DIAGNOSIS_LEASE_GRACE_SEC", "DIAGNOSIS_PENDING_TTL_MINUTES",
	"ALERT_EVAL_INTERVAL_SEC", "ALERT_AUTODIAG_ENABLED", "ALERT_COOLDOWN_SEC",
	"ALERT_NODE_CONCURRENCY", "ALERT_GLOBAL_CONCURRENCY", "ALERT_WEBHOOK_URL",
	"ALERT_WEBHOOK_TIMEOUT_SEC", "ALERT_RETENTION_DAYS", "ALERT_INBOUND_TOKEN",
	"ALERT_INBOUND_AUTODIAG", "ALERT_INBOUND_PROJECT_ID",
	"ALERT_METRIC_RULE_SUSTAINED", "ALERT_AUTO_RESOLVE", "ALERT_NOTIFY_ASYNC",
	"ALERT_NOTIFY_AGGREGATE", "ALERT_NOTIFY_RETRY", "ALERT_NOTIFY_WORKERS", "ALERT_NOTIFY_RATE_PER_MIN",
	"AGENT_RELEASE_MANIFEST_PATH", "AGENT_RELEASE_MANIFEST_URL", "AGENT_RELEASE_CACHE_TTL_SEC",
}

// TestLoadYAMLParityNewKeys 后补键面逐键生效：此前只能走 env 的每个键，
// YAML-only 写入后都必须落到对应字段——含三态键的显式 0 与缺省为 true 的
// 开关被显式关闭。
func TestLoadYAMLParityNewKeys(t *testing.T) {
	unsetEnvForTest(t, parityEnvKeys...)
	cfg := loadYAMLOnly(t, `database:
  driver: sqlite
  db_name: ./data/app.db
  ssl_mode: require
app:
  name: manage-service
  version: 9.8.7
alert:
  eval_interval_sec: 30
  autodiag_enabled: true
  cooldown_sec: 600
  node_concurrency: 2
  global_concurrency: 20
  webhook_url: https://hook.example/x
  webhook_timeout_sec: 4
  retention_days: 0
  inbound_token: yaml-inbound
  inbound_autodiag: true
  inbound_project_id: 7
  metric_rule_sustained: true
  auto_resolve: true
  notify_async: true
  notify_aggregate: true
  notify_retry_enabled: true
  notify_workers: 6
  notify_rate_limit_per_minute: 30
terminal:
  long_poll_enabled: true
  retention_days: 3
  idle_timeout_min: 12
  legacy_authz: true
metrics:
  token: yaml-metrics-token
bpf_telemetry:
  history_window_hours: 12
  retention_hours: 0
  max_items_per_payload: 250
  rollup_enabled: false
  rollup_1m_retention_hours: 0
  rollup_5m_retention_hours: 100
  rollup_1h_retention_hours: 0
event:
  dispatch_interval_sec: 2
  max_attempts: 3
  retry_base_sec: 9
  webhook_timeout_sec: 6
  agent_watch_interval_sec: 11
  task_watch_interval_sec: 13
tracing:
  endpoint: tempo:4317
  protocol: http
  insecure: false
  sample_rate: 0.25
idempotency:
  retention_hours: 5
coordination:
  enabled: false
verify:
  worker_interval_sec: 5
  baseline_window_sec: 300
  verify_window_sec: 120
  verify_after_sec: 60
security:
  enabled: false
  csp_mode: enforce
  hsts: true
otel_export:
  enabled: true
  endpoint: http://otel:4318
  interval_sec: 15
  batch_size: 100
  queue_size: 4
  timeout_sec: 5
ai:
  attachment_dir: /tmp/att
  max_attachment_bytes: 1048576
  max_attachments_per_message: 2
  attachment_text_bytes: 2048
  attachment_ttl_hours: 1
release:
  dir: /tmp/rel
  max_artifact_bytes: 1048576
  max_manifest_bytes: 2048
agent_release:
  manifest_path: /etc/manifest.json
  manifest_url: https://rel.example/m.json
  cache_ttl_sec: 120
diagnosis:
  default_duration_sec: 30
  max_duration_sec: 300
  max_evidence_bytes: 1024
  result_ttl_hours: 24
  lease_grace_sec: 60
  pending_ttl_minutes: 20
artifact:
  retention_hours: 0
  upload_grace_hours: 0
cors_allow_origins: ["https://a.example", "https://b.example"]
redis:
  host: 127.0.0.1
  db: 3
agent:
  tcp_require_cert: true
  token_cache_ttl_sec: 45
  http_max_body_bytes: 33554432
auth:
  cookie:
    touch_interval_sec: 0
`)
	type kv struct {
		name string
		got  any
		want any
	}
	for _, c := range []kv{
		{"app.version", cfg.App.Version, "9.8.7"},
		{"database.ssl_mode", cfg.Database.SSLMode, "require"},
		{"redis.db", cfg.Redis.DB, 3},
		{"agent.tcp_require_cert", cfg.Agent.TCPRequireCert, true},
		{"agent.token_cache_ttl_sec", cfg.Agent.TokenCacheTTLSec, 45},
		{"agent.http_max_body_bytes", cfg.Agent.HTTPMaxBodyBytes, int64(33554432)},
		{"auth.cookie.touch_interval_sec", cfg.Auth.Cookie.TouchIntervalSec, 0},
		{"alert.eval_interval_sec", cfg.Alert.EvalIntervalSec, 30},
		{"alert.autodiag_enabled", cfg.Alert.AutoDiagEnabled, true},
		{"alert.cooldown_sec", cfg.Alert.CooldownSec, 600},
		{"alert.node_concurrency", cfg.Alert.NodeConcurrency, 2},
		{"alert.global_concurrency", cfg.Alert.GlobalConcurrency, 20},
		{"alert.webhook_url", cfg.Alert.WebhookURL, "https://hook.example/x"},
		{"alert.webhook_timeout_sec", cfg.Alert.WebhookTimeoutSec, 4},
		{"alert.retention_days", cfg.Alert.RetentionDays, 0},
		{"alert.inbound_token", cfg.Alert.InboundToken, "yaml-inbound"},
		{"alert.inbound_autodiag", cfg.Alert.InboundAutoDiag, true},
		{"alert.inbound_project_id", cfg.Alert.InboundProjectID, uint64(7)},
		{"alert.metric_rule_sustained", cfg.Alert.MetricRuleSustained, true},
		{"alert.auto_resolve", cfg.Alert.AutoResolve, true},
		{"alert.notify_async", cfg.Alert.NotifyAsync, true},
		{"alert.notify_aggregate", cfg.Alert.NotifyAggregate, true},
		{"alert.notify_retry_enabled", cfg.Alert.NotifyRetryEnabled, true},
		{"alert.notify_workers", cfg.Alert.NotifyWorkers, 6},
		{"alert.notify_rate_limit_per_minute", cfg.Alert.NotifyRateLimitPerMinute, 30},
		{"terminal.long_poll_enabled", cfg.Terminal.LongPollEnabled, true},
		{"terminal.retention_days", cfg.Terminal.RetentionDays, 3},
		{"terminal.idle_timeout_min", cfg.Terminal.IdleTimeoutMin, 12},
		{"terminal.legacy_authz", cfg.Terminal.LegacyAuthz, true},
		{"metrics.token", cfg.Metrics.Token, "yaml-metrics-token"},
		{"bpf_telemetry.history_window_hours", cfg.BPFTelemetry.HistoryWindowHours, 12},
		{"bpf_telemetry.retention_hours", cfg.BPFTelemetry.RetentionHours, 0},
		{"bpf_telemetry.max_items_per_payload", cfg.BPFTelemetry.MaxItemsPerPayload, 250},
		{"bpf_telemetry.rollup_enabled", cfg.BPFTelemetry.RollupEnabled, false},
		{"bpf_telemetry.rollup_1m_retention_hours", cfg.BPFTelemetry.Rollup1mRetentionHours, 0},
		{"bpf_telemetry.rollup_5m_retention_hours", cfg.BPFTelemetry.Rollup5mRetentionHours, 100},
		{"bpf_telemetry.rollup_1h_retention_hours", cfg.BPFTelemetry.Rollup1hRetentionHours, 0},
		{"event.dispatch_interval_sec", cfg.Event.DispatchIntervalSec, 2},
		{"event.max_attempts", cfg.Event.MaxAttempts, 3},
		{"event.retry_base_sec", cfg.Event.RetryBaseSec, 9},
		{"event.webhook_timeout_sec", cfg.Event.WebhookTimeoutSec, 6},
		{"event.agent_watch_interval_sec", cfg.Event.AgentWatchIntervalSec, 11},
		{"event.task_watch_interval_sec", cfg.Event.TaskWatchIntervalSec, 13},
		{"tracing.endpoint", cfg.Tracing.Endpoint, "tempo:4317"},
		{"tracing.protocol", cfg.Tracing.Protocol, "http"},
		{"tracing.insecure", cfg.Tracing.Insecure, false},
		{"tracing.sample_rate", cfg.Tracing.SampleRate, 0.25},
		{"idempotency.retention_hours", cfg.Idempotency.RetentionHours, 5},
		{"coordination.enabled", cfg.Coordination.Enabled, false},
		{"verify.worker_interval_sec", cfg.Verify.WorkerIntervalSec, 5},
		{"verify.baseline_window_sec", cfg.Verify.BaselineWindowSec, 300},
		{"verify.verify_window_sec", cfg.Verify.VerifyWindowSec, 120},
		{"verify.verify_after_sec", cfg.Verify.VerifyAfterSec, 60},
		{"security.enabled", cfg.Security.Enabled, false},
		{"security.csp_mode", cfg.Security.CSPMode, "enforce"},
		{"security.hsts", cfg.Security.HSTS, true},
		{"otel_export.enabled", cfg.OTelExport.Enabled, true},
		{"otel_export.endpoint", cfg.OTelExport.Endpoint, "http://otel:4318"},
		{"otel_export.interval_sec", cfg.OTelExport.IntervalSec, 15},
		{"otel_export.batch_size", cfg.OTelExport.BatchSize, 100},
		{"otel_export.queue_size", cfg.OTelExport.QueueSize, 4},
		{"otel_export.timeout_sec", cfg.OTelExport.TimeoutSec, 5},
		{"ai.attachment_dir", cfg.AI.AttachmentDir, "/tmp/att"},
		{"ai.max_attachment_bytes", cfg.AI.MaxAttachmentBytes, int64(1048576)},
		{"ai.max_attachments_per_message", cfg.AI.MaxAttachmentsPerMessage, 2},
		{"ai.attachment_text_bytes", cfg.AI.AttachmentTextBytes, int64(2048)},
		{"ai.attachment_ttl_hours", cfg.AI.AttachmentTTLHours, 1},
		{"release.dir", cfg.Release.Dir, "/tmp/rel"},
		{"release.max_artifact_bytes", cfg.Release.MaxArtifactBytes, int64(1048576)},
		{"release.max_manifest_bytes", cfg.Release.MaxManifestBytes, int64(2048)},
		{"agent_release.manifest_path", cfg.AgentRelease.ManifestPath, "/etc/manifest.json"},
		{"agent_release.manifest_url", cfg.AgentRelease.ManifestURL, "https://rel.example/m.json"},
		{"agent_release.cache_ttl_sec", cfg.AgentRelease.CacheTTLSec, 120},
		{"diagnosis.default_duration_sec", cfg.Diagnosis.DefaultDurationSec, 30},
		{"diagnosis.max_duration_sec", cfg.Diagnosis.MaxDurationSec, 300},
		{"diagnosis.max_evidence_bytes", cfg.Diagnosis.MaxEvidenceBytes, int64(1024)},
		{"diagnosis.result_ttl_hours", cfg.Diagnosis.ResultTTLHours, 24},
		{"diagnosis.lease_grace_sec", cfg.Diagnosis.LeaseGraceSec, 60},
		{"diagnosis.pending_ttl_minutes", cfg.Diagnosis.PendingTTLMinutes, 20},
		{"artifact.retention_hours", cfg.Artifact.RetentionHours, 0},
		{"artifact.upload_grace_hours", cfg.Artifact.UploadGraceHours, 0},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if got := strings.Join(cfg.CORSAllowOrigins, ","); got != "https://a.example,https://b.example" {
		t.Errorf("cors_allow_origins = %q", got)
	}
}

// TestLoadYAMLParityDefaultsUnchanged 后补段落一个键都不写时，生效值必须与
// 接线前逐值一致（纯 env 路径的硬缺省，零行为变化）。
func TestLoadYAMLParityDefaultsUnchanged(t *testing.T) {
	unsetEnvForTest(t, parityEnvKeys...)
	cfg := loadYAMLOnly(t, yamlOnlyBase)
	for _, c := range []struct {
		name string
		got  any
		want any
	}{
		{"app.version", cfg.App.Version, "1.0.0"},
		{"database.ssl_mode", cfg.Database.SSLMode, "disable"},
		{"redis", cfg.Redis, (*RedisConfig)(nil)},
		{"agent.tcp_require_cert", cfg.Agent.TCPRequireCert, false},
		{"agent.token_cache_ttl_sec", cfg.Agent.TokenCacheTTLSec, 0},
		{"auth.cookie.touch_interval_sec", cfg.Auth.Cookie.TouchIntervalSec, 60},
		{"alert.eval_interval_sec", cfg.Alert.EvalIntervalSec, 60},
		{"alert.autodiag_enabled", cfg.Alert.AutoDiagEnabled, false},
		{"alert.cooldown_sec", cfg.Alert.CooldownSec, 1800},
		{"alert.retention_days", cfg.Alert.RetentionDays, 180},
		{"alert.metric_rule_sustained", cfg.Alert.MetricRuleSustained, false},
		{"alert.auto_resolve", cfg.Alert.AutoResolve, false},
		{"alert.notify_async", cfg.Alert.NotifyAsync, false},
		{"alert.notify_aggregate", cfg.Alert.NotifyAggregate, false},
		{"alert.notify_retry_enabled", cfg.Alert.NotifyRetryEnabled, false},
		{"alert.notify_workers", cfg.Alert.NotifyWorkers, 2},
		{"alert.notify_rate_limit_per_minute", cfg.Alert.NotifyRateLimitPerMinute, 0},
		{"terminal.long_poll_enabled", cfg.Terminal.LongPollEnabled, false},
		{"terminal.retention_days", cfg.Terminal.RetentionDays, 7},
		{"terminal.idle_timeout_min", cfg.Terminal.IdleTimeoutMin, 30},
		{"metrics.token", cfg.Metrics.Token, ""},
		{"bpf_telemetry.retention_hours", cfg.BPFTelemetry.RetentionHours, 720},
		{"bpf_telemetry.rollup_enabled", cfg.BPFTelemetry.RollupEnabled, true},
		{"bpf_telemetry.rollup_5m_retention_hours", cfg.BPFTelemetry.Rollup5mRetentionHours, 2160},
		{"event.dispatch_interval_sec", cfg.Event.DispatchIntervalSec, 5},
		{"idempotency.retention_hours", cfg.Idempotency.RetentionHours, 24},
		{"coordination.enabled", cfg.Coordination.Enabled, true},
		{"verify.verify_after_sec", cfg.Verify.VerifyAfterSec, 300},
		{"cors_allow_origins", len(cfg.CORSAllowOrigins), 0},
		{"security.enabled", cfg.Security.Enabled, true},
		{"security.csp_mode", cfg.Security.CSPMode, "report-only"},
		{"tracing.insecure", cfg.Tracing.Insecure, true},
		{"tracing.protocol", cfg.Tracing.Protocol, "grpc"},
		{"otel_export.enabled", cfg.OTelExport.Enabled, false},
		{"otel_export.endpoint", cfg.OTelExport.Endpoint, "http://127.0.0.1:4318"},
		{"diagnosis.max_duration_sec", cfg.Diagnosis.MaxDurationSec, 600},
		{"artifact.retention_hours", cfg.Artifact.RetentionHours, 168},
		{"artifact.upload_grace_hours", cfg.Artifact.UploadGraceHours, 24},
		{"release.dir", cfg.Release.Dir, "./data/releases"},
		{"agent_release.cache_ttl_sec", cfg.AgentRelease.CacheTTLSec, 60},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v（缺省被接线改动）", c.name, c.got, c.want)
		}
	}
}

// TestLoadYAMLParityEnvStillWins 后补段落 env 仍优先于 YAML。
func TestLoadYAMLParityEnvStillWins(t *testing.T) {
	unsetEnvForTest(t, parityEnvKeys...)
	loadYAMLOnly(t, yamlOnlyBase+"otel_export:\n  interval_sec: 15\nsecurity:\n  enabled: false\n")
	for k, v := range map[string]string{
		"OTEL_EXPORT_INTERVAL_SEC":   "99",
		"SECURITY_HEADERS_ENABLED":   "true",
		"VERIFY_AFTER_SEC":           "77",
		"DIAGNOSIS_MAX_DURATION_SEC": "123",
	} {
		t.Setenv(k, v)
	}
	if err := Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if GlobalConfig.OTelExport.IntervalSec != 99 || !GlobalConfig.Security.Enabled ||
		GlobalConfig.Verify.VerifyAfterSec != 77 || GlobalConfig.Diagnosis.MaxDurationSec != 123 {
		t.Fatalf("env 未覆盖 YAML: otel=%d security=%v verify_after=%d diag_max=%d",
			GlobalConfig.OTelExport.IntervalSec, GlobalConfig.Security.Enabled,
			GlobalConfig.Verify.VerifyAfterSec, GlobalConfig.Diagnosis.MaxDurationSec)
	}
}

// TestParityEnvKeysStillReadFromEnv 源码级守护：后补段落对应的每个 env 键
// 必须仍由 env 访问器读取。接线 YAML 缺省时最容易犯的错是把
// `config.GetIntWithDefault("KEY", 缺省)` 整个换成裸的 YAML 取值表达式——
// YAML 生效了，env 反而失效（本测试就是在这个错误被既有用例抓住之后加的）。
func TestParityEnvKeysStillReadFromEnv(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "config.go", nil, 0)
	if err != nil {
		t.Fatalf("parse config.go: %v", err)
	}
	accessors := map[string]bool{
		"Get": true, "GetIntWithDefault": true, "GetStringWithDefault": true,
		"GetBool": true, "parseBoolDefault": true, "parseInt64Default": true,
		"parseFloatDefault": true, "splitCSVDefault": true,
		"Getenv": true, // 文档别名（DATABASE_SSL_MODE / SSL_MODE 等）直接读进程 env
	}
	read := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch fn := call.Fun.(type) {
		case *ast.SelectorExpr:
			name = fn.Sel.Name
		case *ast.Ident:
			name = fn.Name
		}
		if !accessors[name] || len(call.Args) == 0 {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			read[lit.Value[1:len(lit.Value)-1]] = true // BasicLit 含首尾引号
		}
		return true
	})
	var missing []string
	for _, k := range parityEnvKeys {
		if !read[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("这些 env 键在 config.go 里已不被任何 env 访问器读取（env 覆盖失效）：\n  %s",
			strings.Join(missing, "\n  "))
	}
}

func TestMetricRawPurgeOverride(t *testing.T) {
	cfg := loadYAMLOnly(t, yamlOnlyBase)
	if cfg.Metric.PurgeRolledUpRaw != nil {
		t.Fatal("unset override should preserve the configured raw window")
	}
	for _, value := range []string{"false", "true"} {
		t.Setenv("METRIC_PURGE_ROLLED_UP_RAW", value)
		if err := Init(); err != nil {
			t.Fatal(err)
		}
		got := GlobalConfig.Metric.PurgeRolledUpRaw
		if got == nil || *got != (value == "true") {
			t.Fatalf("raw purge override did not load %q", value)
		}
	}
}
