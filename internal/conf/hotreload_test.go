package conf

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 白名单字段必须生效，非白名单字段（DB/端口/敏感值/连接参数）必须原样
// 不动——热更白名单是安全边界，这条是它的核心断言。
func TestApplyHotReloadWhitelistOnly(t *testing.T) {
	live := &Config{}
	live.Log.Level = "info"
	live.Server.Port = 18080
	live.Database.Host = "db.local"
	live.Auth.JWTSecret = "local-secret"
	live.Alert.CooldownSec = 1800

	next := *live // 深一层的值拷贝足以覆盖本用例（无嵌套指针变更）
	next.Log.Level = "debug"
	next.Audit.ReadEnabled = true
	next.Alert.CooldownSec = 60
	next.Alert.AutoDiagEnabled = true
	next.Diagnosis.MaxDurationSec = 900
	// 非白名单：远程文档里写了但不许生效
	next.Server.Port = 9999
	next.Database.Host = "evil.db"
	next.Auth.JWTSecret = "remote-secret"
	next.Agent.HTTPListenAddr = "0.0.0.0:9999"

	applied, ignored := ApplyHotReload(live, &next)

	wantApplied := map[string]bool{
		"log.level":                  true,
		"audit.read_enabled":         true,
		"alert.cooldown_sec":         true,
		"alert.autodiag_enabled":     true,
		"diagnosis.max_duration_sec": true,
	}
	if len(applied) != len(wantApplied) {
		t.Fatalf("applied = %v, want %v", applied, wantApplied)
	}
	for _, p := range applied {
		if !wantApplied[p] {
			t.Errorf("白名单外字段被应用: %s", p)
		}
	}

	if live.Log.Level != "debug" || !live.Audit.ReadEnabled ||
		live.Alert.CooldownSec != 60 || !live.Alert.AutoDiagEnabled ||
		live.Diagnosis.MaxDurationSec != 900 {
		t.Fatalf("白名单字段未生效: log=%q audit=%v alert=%+v diag=%+v",
			live.Log.Level, live.Audit.ReadEnabled, live.Alert, live.Diagnosis)
	}

	// 非白名单字段一个都不能动
	if live.Server.Port != 18080 {
		t.Errorf("server.port 被热更改写: %d", live.Server.Port)
	}
	if live.Database.Host != "db.local" {
		t.Errorf("database.host 被热更改写: %q", live.Database.Host)
	}
	if live.Auth.JWTSecret != "local-secret" {
		t.Errorf("auth.jwt_secret 被热更改写: %q", live.Auth.JWTSecret)
	}
	if live.Agent.HTTPListenAddr != "" {
		t.Errorf("agent.http_listen_addr 被热更改写: %q", live.Agent.HTTPListenAddr)
	}

	// 被拒绝的变更必须出现在 ignored（供调用方 warn——「改了没生效」不能静默）。
	// auth.jwt_secret 不在其中：yaml:"-" 字段结构性不可达远程文档，diff 直接跳过。
	for _, p := range []string{"server.port", "database.host", "agent.http_listen_addr"} {
		found := false
		for _, ig := range ignored {
			if ig == p {
				found = true
			}
		}
		if !found {
			t.Errorf("ignored 缺少被拒路径 %s: %v", p, ignored)
		}
	}
}

// 无变更时空返回；next 不得被改写（ListenCtx 契约：onChange 收到的指针归库所有）。
func TestApplyHotReloadNoChangeAndNextUntouched(t *testing.T) {
	live := &Config{}
	live.Log.Level = "info"
	live.Alert.CooldownSec = 1800
	next := *live

	applied, ignored := ApplyHotReload(live, &next)
	if len(applied) != 0 || len(ignored) != 0 {
		t.Fatalf("无变更时应空返回: applied=%v ignored=%v", applied, ignored)
	}

	next.Alert.CooldownSec = 60
	next.Server.Port = 9999
	snapshot := next
	if _, _ = ApplyHotReload(live, &next); !reflect.DeepEqual(next, snapshot) {
		t.Fatal("ApplyHotReload 不得修改 next")
	}
	if next.Alert.CooldownSec != 60 || next.Server.Port != 9999 {
		t.Fatalf("next 被改写: %+v", next)
	}
}

// 指针型字段（redis 节从无到有）也必须被拦下并计入 ignored。
func TestApplyHotReloadBlocksPointerSection(t *testing.T) {
	live := &Config{}
	next := *live
	next.Redis = &RedisConfig{Host: "remote-redis", Port: 6379}

	applied, ignored := ApplyHotReload(live, &next)
	if live.Redis != nil {
		t.Fatal("redis 节被热更创建（连接参数绝不允许远程改）")
	}
	if len(applied) != 0 {
		t.Fatalf("applied 应为空: %v", applied)
	}
	if len(ignored) != 1 || ignored[0] != "redis" {
		t.Fatalf("ignored = %v, want [redis]", ignored)
	}
}

// 远程 dataId 的 schema 敏感字段（yaml:"-"）结构性无法覆盖：文档里写了也
// 解析不进来（issue #21 判据 4，对齐平台 check-nacos-configs 门禁）。
func TestRemoteSchemaIgnoresSecrets(t *testing.T) {
	doc := `
auth:
  jwt_secret: "remote-leak"
  admin_initial_password: "remote-leak"
agent:
  register_token: "remote-leak"
database:
  password: "remote-leak"
redis:
  password: "remote-leak"
clickhouse:
  password: "remote-leak"
ai_service:
  token: "remote-leak"
repository:
  signing_key_passphrase: "remote-leak"
nacos:
  addr: "attacker:8848"
`
	var got Config
	if err := yaml.Unmarshal([]byte(doc), &got); err != nil {
		t.Fatalf("unmarshal 失败: %v", err)
	}
	secrets := map[string]string{
		"auth.jwt_secret":                   got.Auth.JWTSecret,
		"auth.admin_initial_password":       got.Auth.AdminInitialPassword,
		"agent.register_token":              got.Agent.RegisterToken,
		"database.password":                 got.Database.Password,
		"redis.password":                    redisPassword(got.Redis),
		"clickhouse.password":               got.ClickHouse.Password,
		"ai_service.token":                  got.AIService.Token,
		"repository.signing_key_passphrase": got.Repository.SigningKeyPassphrase,
		"nacos.addr":                        got.Nacos.Addr,
	}
	for path, v := range secrets {
		if v != "" {
			t.Errorf("敏感/连接参数 %s 被远程文档覆盖: %q", path, v)
		}
	}
}

func redisPassword(c *RedisConfig) string {
	if c == nil {
		return ""
	}
	return c.Password
}

// 启动期首读：远程合并快照里的**全部非敏感字段**整份生效——包括运行期
// 不可热更的 server.port / database.host / redis 连接（启动时尚未构造连接池，
// 远程就是启动配置真相源）；敏感字段保持 baseline 深拷贝里的本地值。
func TestApplyStartupAppliesFullConfigAndKeepsSecrets(t *testing.T) {
	live := &Config{}
	live.Server.Port = 18080
	live.Server.Mode = "release"
	live.Auth.JWTSecret = "local-secret"
	live.Auth.AdminInitialPassword = "local-admin"
	live.Database.Host = "db.local"
	live.Redis = &RedisConfig{Host: "redis.local", Port: 6379, Password: "local-redis-pass", DB: 0}

	next := *live
	next.Server.Port = 9999
	next.Database.Host = "remote.db"
	next.Log.Level = "debug"
	next.Alert.CooldownSec = 60
	next.Redis = &RedisConfig{Host: "remote.redis", Port: 6380, Password: live.Redis.Password, DB: 3}

	applied := ApplyStartup(live, &next)

	if live.Server.Port != 9999 || live.Database.Host != "remote.db" || live.Log.Level != "debug" || live.Alert.CooldownSec != 60 {
		t.Fatalf("启动期远程字段未整份生效: port=%d db=%q log=%q cooldown=%d",
			live.Server.Port, live.Database.Host, live.Log.Level, live.Alert.CooldownSec)
	}
	if live.Redis == nil || live.Redis.Host != "remote.redis" || live.Redis.Port != 6380 || live.Redis.DB != 3 {
		t.Fatalf("redis 段未生效: %+v", live.Redis)
	}
	// yaml:"-" 的敏感字段不在远程解码面：baseline 深拷贝带入的本地值原样保留。
	if live.Auth.JWTSecret != "local-secret" || live.Auth.AdminInitialPassword != "local-admin" {
		t.Fatalf("敏感字段被改写: jwt=%q admin=%q", live.Auth.JWTSecret, live.Auth.AdminInitialPassword)
	}
	if live.Redis.Password != "local-redis-pass" {
		t.Fatalf("redis.password 被改写: %q", live.Redis.Password)
	}

	want := map[string]bool{"server.port": true, "database.host": true, "log.level": true, "alert.cooldown_sec": true}
	got := map[string]bool{}
	for _, p := range applied {
		got[p] = true
	}
	for p := range want {
		if !got[p] {
			t.Errorf("applied 缺少变化字段 %s: %v", p, applied)
		}
	}
	for p := range got {
		if strings.HasPrefix(p, "auth.") {
			t.Errorf("敏感字段不应出现在 applied: %s", p)
		}
	}
}

// nil 安全：调用方传 nil 时 no-op。
func TestApplyStartupNilSafe(t *testing.T) {
	if got := ApplyStartup(nil, &Config{}); got != nil {
		t.Fatalf("nil live 应 no-op: %v", got)
	}
	live := &Config{}
	if got := ApplyStartup(live, nil); got != nil {
		t.Fatalf("nil next 应 no-op: %v", got)
	}
}

// 配置模板入库（issue #21 交付）：必须能整体解析进 Config，且模板自身
// 不含任何敏感键——防止模板被当成「往 Nacos 里抄什么」的错误示范。
func TestNacosConfigExampleTemplate(t *testing.T) {
	data, err := os.ReadFile("../../etc/nacos-config.yaml.example")
	if err != nil {
		t.Fatalf("读取模板失败: %v", err)
	}
	var got Config
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("模板解析失败（schema 与 yaml tag 失配）: %v", err)
	}
	// 敏感键不允许作为 YAML 键出现在模板里（行首 key: 形态；注释行以 # 开头
	// 不算——注释里点名「这些键不写」是文档要求）
	secretKey := regexp.MustCompile(`(?m)^\s*(jwt_secret|admin_initial_password|register_token|password|signing_key_passphrase|client_secret|token)\s*:`)
	if m := secretKey.FindString(string(data)); m != "" {
		t.Errorf("模板不得出现敏感键 %q（判据 4：敏感值不写进 Nacos）", strings.TrimSpace(m))
	}
	// 即便有人硬塞敏感键进文档，schema 也必须解析不进来
	var withSecret Config
	if err := yaml.Unmarshal([]byte("auth:\n  jwt_secret: x\ndatabase:\n  password: y\n"), &withSecret); err != nil {
		t.Fatalf("unmarshal 失败: %v", err)
	}
	if withSecret.Auth.JWTSecret != "" || withSecret.Database.Password != "" {
		t.Fatal("yaml:\"-\" 未挡住敏感字段")
	}
	// 白名单字段必须出现在模板里（运维照抄即得热更面）
	for _, key := range []string{"level:", "read_enabled:", "autodiag_enabled:", "cooldown_sec:", "max_duration_sec:", "lease_grace_sec:"} {
		if !strings.Contains(string(data), key) {
			t.Errorf("模板缺少热更白名单键 %q", key)
		}
	}
	if got.Server.Port != 18080 || got.App.Name != "manage-service" {
		t.Fatalf("模板值未落到 Config: server.port=%d app.name=%q", got.Server.Port, got.App.Name)
	}
}
