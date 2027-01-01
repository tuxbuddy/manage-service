// Package conf 加载服务配置：env 优先（oekit/core/config），本地 YAML 底走
// etc/ 约定（LoadBootstrap）或显式 CONFIG_PATH（LoadFile）。
package conf

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/core/config"
)

// Config 是服务配置的运行时形态：env + 本地 YAML 构建，启用 Nacos 配置面
// （NACOS_CONFIG_ENABLED，issue #21）后再叠加远程 dataId。
//
// yaml 标签定义远程 dataId 的 schema（snake_case，与 etc/config.yaml 同形，
// 见 etc/nacos-config.yaml.example 模板）。敏感字段打 `yaml:"-"`：远程
// 配置结构性无法覆盖密码/密钥（敏感值只走 env/本地，对齐平台
// check-nacos-configs 门禁判据）。优先级：启用时 Nacos 非零值 > env > 本地
// YAML；未启用时 env > 本地 YAML（与接入前一致，零行为变化）。
type Config struct {
	Server ServerConfig `yaml:"server"`
	// RPC 对内 Kitex RPC 服务面配置（服务间调用面）。
	RPC RPCConfig `yaml:"rpc"`
	// NNS 服务注册与发现配置。连接参数只走 env/本地（yaml:"-"：远程
	// 配置不能改「从哪读注册中心」，issue #21 口径同 Nacos 连接参数）。
	NNS        NNSConfig        `yaml:"-"`
	Database   DatabaseConfig   `yaml:"database"`
	Redis      *RedisConfig     `yaml:"redis"`
	Log        LogConfig        `yaml:"log"`
	App        AppConfig        `yaml:"app"`
	Agent      AgentConfig      `yaml:"agent"`
	Relay      RelayConfig      `yaml:"relay"`
	Auth       AuthConfig       `yaml:"auth"`
	Repository RepositoryConfig `yaml:"repository"`
	Artifact   ArtifactConfig   `yaml:"artifact"`
	Release    ReleaseConfig    `yaml:"release"`
	// Blob 文件型数据（运维物料 / AI 附件 / agent 发布物）的存储后端：
	// 缺省 local（本地目录），可切 s3（S3 兼容对象存储）。
	Blob       BlobConfig       `yaml:"blob"`
	Command    CommandConfig    `yaml:"command"`
	PluginData PluginDataConfig `yaml:"plugin_data"`
	Metric     MetricConfig     `yaml:"metric"`
	// Terminal 远程终端控制面行为（issue #95/#96）。
	Terminal TerminalConfig `yaml:"terminal"`
	// Metrics /metrics 抓取面鉴权（issue #66）：Token 空 = 端点关闭。
	Metrics      MetricsConfig      `yaml:"metrics"`
	BPFTelemetry BPFTelemetryConfig `yaml:"bpf_telemetry"`
	Audit        AuditConfig        `yaml:"audit"`
	Event        EventConfig        `yaml:"event"`
	// Idempotency 业务写接口幂等键（issue #29）。
	Idempotency IdempotencyConfig `yaml:"idempotency"`
	// Coordination 周期入口多副本协调（issue #22）。
	Coordination CoordinationConfig `yaml:"coordination"`
	// Verify 修复效果验证任务（issue #31）。
	Verify          VerifyConfig  `yaml:"verify"`
	ShutdownTimeout time.Duration `yaml:"-"`
	// CORSAllowOrigins 显式 Origin 白名单（issue #28）：空 = 不装配 CORS
	// 中间件，跨域请求被浏览器明确拒绝；非空 = 按列表渲染
	// Access-Control-Allow-Origin。不再有「空 = ["*"]」的静默通配缺省。
	CORSAllowOrigins []string `yaml:"cors_allow_origins"`
	// Security 控制台安全响应头（issue #73）：CSP 缺省 Report-Only 上线
	// 观察（一周后可切 enforce），nosniff / Referrer-Policy /
	// Permissions-Policy 缺省随总开关下发。
	Security SecurityConfig `yaml:"security"`
	// Tracing OTLP 导出；Endpoint 空 = 只装本地 provider。
	Tracing TracingConfig `yaml:"tracing"`
	// OTelExport 指标与内核事件的 OpenTelemetry 语义导出（issue #39）；
	// 缺省关闭（Enabled=false），开启才拉起导出协程。
	OTelExport OTelExportConfig `yaml:"otel_export"`
	// ClickHouse 可选指标存储；URL 为空时使用关系库。
	ClickHouse ClickHouseConfig `yaml:"clickhouse"`
	// AI 会话附件本地兼容存储（issue #4 收敛后 manage-service 不再维护
	// LLM 会话主链路，只保留存量附件的兼容读写与清扫）。
	AI AIConfig `yaml:"ai"`
	// AIService 上游 ai-service 地址与凭据（issue #4：AI 能力收敛）。
	AIService AIServiceConfig `yaml:"ai_service"`
	// Diagnosis 远程内核诊断任务执行约束（issue #9）。
	Diagnosis DiagnosisConfig `yaml:"diagnosis"`
	// Alert 内核异常告警规则与 L1→L2 自动诊断联动（issue #10）。
	Alert AlertConfig `yaml:"alert"`
	// Vuln CVE 发现面（TuxBuddy#32 分期 1）：扫描默认关，见 VulnConfig。
	Vuln VulnConfig `yaml:"vuln"`
	// Baseline 安全基线面（TuxBuddy#35 一期）：扫描默认关，见 BaselineConfig。
	Baseline BaselineConfig `yaml:"baseline"`
	// AgentRelease agent 自助升级清单发布面（manage-agent#38 M4）。
	AgentRelease AgentReleaseConfig `yaml:"agent_release"`
	// Nacos Nacos 配置面接入（issue #21 远程 dataId + 热更）。缺省零值 =
	// 不接入，进程行为与接入前一致。连接参数只走 env/本地：远程配置不能
	// 改「从哪读配置」（yaml:"-"）。
	Nacos NacosConfig `yaml:"-"`
}

// AgentReleaseConfig 控制面侧 self-update 清单发布源（manage-agent#38 M4）。
//
// 清单由发布流水线离线 ed25519 签名后落到静态文件或发布存储，
// 控制面只做结构校验与转发，不重签、不改写。
type AgentReleaseConfig struct {
	// ManifestPath 静态预签名清单文件路径（与 ManifestURL 二选一）。
	ManifestPath string `yaml:"manifest_path"`
	// ManifestURL 上游发布存储 URL（按 CacheTTLSec 缓存回源）。
	ManifestURL string `yaml:"manifest_url"`
	// CacheTTLSec 清单源缓存秒数；缺省 60，0 = 每次请求回源。
	CacheTTLSec int `yaml:"cache_ttl_sec"`
}

// AlertConfig 控制内核异常告警的评估节奏与自动诊断联动门控（issue #10）。
type AlertConfig struct {
	// EvalIntervalSec 评估周期（秒）；缺省 60。评估是纯关系库查询 +
	// 有界内存归并，开销与规则数、项目内节点数线性相关。
	EvalIntervalSec int `yaml:"eval_interval_sec"`
	// AutoDiagEnabled 自动诊断联动总开关（ALERT_AUTODIAG_ENABLED，缺省
	// false）：关闭时规则命中只产生告警记录与建议，绝不自动下发诊断任务；
	// 打开后仍要求规则显式 AutoDiagnose=true（双门控），高危模板始终拒绝。
	AutoDiagEnabled bool `yaml:"autodiag_enabled"`
	// CooldownSec 同一规则 + 节点的缺省冷却窗口（秒）；缺省 1800。
	// 规则级 CooldownSec > 0 时覆盖该值。
	CooldownSec int `yaml:"cooldown_sec"`
	// NodeConcurrency 单节点并发诊断上限；缺省 1。在途任务达到上限时
	// 新触发只记告警与抑制原因，不排队不下发。
	NodeConcurrency int `yaml:"node_concurrency"`
	// GlobalConcurrency 全局并发诊断上限；缺省 10（诊断风暴保护）。
	GlobalConcurrency int `yaml:"global_concurrency"`
	// WebhookURL 通用 Webhook 通知地址；空 = 仅控制台告警列表。
	WebhookURL string `yaml:"webhook_url"`
	// WebhookTimeoutSec 单次 Webhook 超时（秒）；缺省 10。
	WebhookTimeoutSec int `yaml:"webhook_timeout_sec"`
	// RetentionDays 终态告警记录保留天数；0 表示不自动清理，缺省 180。
	RetentionDays int `yaml:"retention_days"`
	// InboundToken 外部告警入站共享令牌（issue #38，ALERT_INBOUND_TOKEN）：
	// Alertmanager webhook / Prometheus 推送按此令牌鉴权（AM 无 JWT，用
	// X-Inbound-Token 或 Authorization: Bearer）。空 = 入站端点禁用。
	InboundToken string `yaml:"inbound_token"`
	// InboundAutoDiag 外部告警允许自动诊断联动的第二道门（issue #38，
	// ALERT_INBOUND_AUTODIAG，缺省 false）：与全局 ALERT_AUTODIAG_ENABLED
	// 组成双门控（镜像内部规则的 全局开关 + 规则显式授权），高危模板、
	// 节点准入与并发上限仍由诊断域既有门控把关。
	InboundAutoDiag bool `yaml:"inbound_autodiag"`
	// InboundProjectID 外部告警缺省归属项目（ALERT_INBOUND_PROJECT_ID，
	// 0 = 未配置）：推送未携带 project_id 标签时回落到该项目；两者都缺
	// 时该条告警被拒绝（拒绝原因回显在入站响应里）。
	InboundProjectID uint64 `yaml:"inbound_project_id"`
	// ---- 行为开关（#94 / #97 / #92）：缺省关 = 与旧行为逐字节一致 ----
	// 此前只在 alert 包内读 env，本地 YAML 的 alert.* 写了无效（不在键面
	// 里）；现纳入键面，env 显式设置仍优先。
	// MetricRuleSustained 指标规则「持续成立」语义（ALERT_METRIC_RULE_SUSTAINED，
	// 缺省 false）：关闭时 above/below 任一样本命中即触发；开启时要求窗口内
	// 全部样本超阈。
	MetricRuleSustained bool `yaml:"metric_rule_sustained"`
	// AutoResolve 规则型告警自动恢复（ALERT_AUTO_RESOLVE，缺省 false）：开口
	// 告警连续两轮收到同一目标的新正常样本才恢复。缺测和错误会中断计数。
	AutoResolve bool `yaml:"auto_resolve"`
	// NotifyAsync 通知异步化（ALERT_NOTIFY_ASYNC，缺省 false）：关闭时在评估
	// 循环内同步发送；开启后投递有界队列、固定 worker 池发送。
	NotifyAsync bool `yaml:"notify_async"`
	// NotifyAggregate 风暴聚合（ALERT_NOTIFY_AGGREGATE，缺省 false，仅在
	// NotifyAsync 开启时生效）：同一评估轮内同一规则的多节点命中合并成一条。
	NotifyAggregate bool `yaml:"notify_aggregate"`
	// NotifyRetryEnabled 异步通知失败重试（ALERT_NOTIFY_RETRY，缺省 false）：
	// 指数退避 + 抖动，仍失败落 notify_error。
	NotifyRetryEnabled bool `yaml:"notify_retry_enabled"`
	// NotifyWorkers 异步通知 worker 数（ALERT_NOTIFY_WORKERS，缺省 2）。
	NotifyWorkers int `yaml:"notify_workers"`
	// NotifyRateLimitPerMinute 每渠道每分钟通知上限（ALERT_NOTIFY_RATE_PER_MIN，
	// 缺省 0 = 不限速）。
	NotifyRateLimitPerMinute int `yaml:"notify_rate_limit_per_minute"`
}

// VulnConfig 控制 CVE 发现面的扫描与外呼（TuxBuddy#32 分期 1，issue #112）。
//
// 全部缺省关闭：ScanEnabled=false 时进程不产生任何漏洞扫描行为、不外呼
// OSV、零后台 goroutine；漏洞列表 API 无害常开（无数据即空列表）。
type VulnConfig struct {
	// ScanEnabled 扫描总开关（VULN_SCAN_ENABLED，缺省 false）：门控
	// 定时调度与手动触发接口。列表/详情/统计不受此开关影响。
	ScanEnabled bool `yaml:"scan_enabled"`
	// ScanIntervalHours 定时扫描周期（小时，VULN_SCAN_INTERVAL_HOURS，
	// 缺省 0 = 不定时，只能手动触发）；仅 ScanEnabled=true 时生效。
	// 热启用需重启进程（调度器随进程生命周期拉起，与 relay 插件同语义）。
	ScanIntervalHours int `yaml:"scan_interval_hours"`
	// OSVAPIURL OSV.dev API 基址（VULN_OSV_API_URL，缺省官方
	// https://api.osv.dev/v1）；离线/代理部署可指向自建镜像。
	OSVAPIURL string `yaml:"osv_api_url"`
	// RequestTimeoutSec 单次 OSV HTTP 请求超时（秒）；缺省 30。
	RequestTimeoutSec int `yaml:"request_timeout_sec"`
	// MaxPackagesPerAgent 单节点参与匹配的包数上限（缺省 2000）：
	// 包清单可能有几千行，超限截断并在扫描记录里注明，防失控。
	MaxPackagesPerAgent int `yaml:"max_packages_per_agent"`
	// QueryBatchSize 每次 querybatch 携带的查询数（缺省 500，OSV 上限 1000）。
	QueryBatchSize int `yaml:"query_batch_size"`
	// RemediationEnabled 修复下发总开关（VULN_REMEDIATION_ENABLED，缺省
	// false）：门控漏洞修复计划执行（TuxBuddy#32 分期 2，issue #114）。
	// 开启后仍需控制台对每次下发显式确认（双门控，照 ALERT_AUTODIAG 模式）。
	RemediationEnabled bool `yaml:"remediation_enabled"`
	// OcsaEnabled OCSA 公告源接入开关（VULN_OCSA_ENABLED，缺省 false，
	// issue #113）：开启后扫描流程会增量拉取 OpenCloudOS 安全中心 CSAF
	// 公告到本地 vuln_advisories 并对 opencloudos 节点本地匹配（rpmvercmp）；
	// 关闭时 opencloudos 节点保持显式 unsupported。
	OcsaEnabled bool `yaml:"ocsa_enabled"`
	// OcsaAPIURL OCSA 安全中心 API 基址（VULN_OCSA_API_URL，缺省官方
	// https://security.opencloudos.tech/api/v1/vms/public-info）。
	OcsaAPIURL string `yaml:"ocsa_api_url"`
}

// BaselineConfig 控制安全基线面的触发与对账（安全防护 epic 一期，
// TuxBuddy#35 / manage-service#116）。
//
// 全部缺省关闭：ScanEnabled=false 时进程不产生任何基线扫描触发行为、
// 零后台 goroutine（插件侧另有清单/配置双层默认关，控制面开关只管
// 触发面）；基线列表/统计 API 无害常开（无数据即空列表）。
type BaselineConfig struct {
	// ScanEnabled 扫描触发总开关（BASELINE_SCAN_ENABLED，缺省 false）：
	// 门控定时调度与手动触发接口（触发 = ops plugin_action，不新增
	// agent 协议）。列表/详情/统计不受此开关影响。
	ScanEnabled bool `yaml:"scan_enabled"`
	// ScanIntervalHours 定时扫描周期（小时，BASELINE_SCAN_INTERVAL_HOURS，
	// 缺省 0 = 不定时，只能手动触发）；仅 ScanEnabled=true 时生效。
	// 热启用需重启进程（调度器随进程生命周期拉起，与 vuln 同语义）。
	ScanIntervalHours int `yaml:"scan_interval_hours"`
}

// AIConfig 是会话附件的本地兼容存储配置（LLM/会话字段已随 #4 移除，
// 迁移映射见 docs/AI_CONVERGENCE.md）。
type AIConfig struct {
	// AttachmentDir 会话附件落盘目录；缺省 ./data/ai-attachments。
	AttachmentDir string `yaml:"attachment_dir"`
	// MaxAttachmentBytes 单个附件上限；缺省 20 MiB。
	MaxAttachmentBytes int64 `yaml:"max_attachment_bytes"`
	// MaxAttachmentsPerMessage 单条消息最多附件数；缺省 5。
	MaxAttachmentsPerMessage int `yaml:"max_attachments_per_message"`
	// AttachmentTextBytes 单个附件注入对话上下文的最大字符数；缺省 64 KiB。
	AttachmentTextBytes int64 `yaml:"attachment_text_bytes"`
	// AttachmentTTLHours 未发送附件的保留小时数；缺省 24。
	AttachmentTTLHours int `yaml:"attachment_ttl_hours"`
}

// AIServiceConfig 是上游 ai-service 的接入配置（issue #4）。
type AIServiceConfig struct {
	// BaseURL ai-service 地址（AI_SERVICE_BASE_URL）；空 = AI 能力未接入，
	// 旧 /api/v1/ai 入口按「未配置」语义拒绝（与迁移前 AI_BASE_URL 空
	// 的行为一致）。
	BaseURL string `yaml:"base_url"`
	// Token 服务级令牌（AI_SERVICE_TOKEN，内部信任面）；空 = 透传控制台
	// 用户 JWT（ai-service 与 manage-service 共用同一 HS256 密钥）。
	// 敏感值只走 env/本地（yaml:"-"）。
	Token string `yaml:"-"`
	// TimeoutSec 单次请求/SSE 流超时；缺省 300（多轮工具编排耗时长）。
	TimeoutSec int `yaml:"timeout_sec"`
	// Model 展示用模型名（GET /api/v1/ai/config、/models 兼容视图）。
	Model string `yaml:"model"`
}

// ClickHouseConfig 是指标写入/查询的 ClickHouse HTTP 配置。
type ClickHouseConfig struct {
	URL      string `yaml:"url"`
	Database string `yaml:"database"`
	Table    string `yaml:"table"`
	User     string `yaml:"user"`
	// Password 敏感值只走 env/本地（yaml:"-"）。
	Password string `yaml:"-"`
}

// SecurityConfig 安全响应头配置（issue #73）。
type SecurityConfig struct {
	// Enabled 总开关（缺省 true）：关闭后不下发任何安全响应头。
	Enabled bool `yaml:"enabled"`
	// CSPMode Content-Security-Policy 模式：
	//   - report-only（缺省）：下发 CSP-Report-Only，浏览器只告警不拦截；
	//   - enforce：下发强制 CSP；
	//   - off：不下发 CSP（其余安全头不受影响）。
	CSPMode string `yaml:"csp_mode"`
	// HSTS 是否下发 Strict-Transport-Security（缺省 false）：生产通常由
	// 网关终结 TLS 并下发 HSTS；后端直连 TLS 场景再打开。
	HSTS bool `yaml:"hsts"`
}

// MetricsConfig 进程级 /metrics 抓取面（issue #66）。
type MetricsConfig struct {
	// Token Bearer 抓取令牌（METRICS_TOKEN）：空 = 端点关闭——任何请求
	// 401（判据：未带凭据访问 /metrics 必须非 200）；非空 = 仅
	// Authorization: Bearer <token> 可抓取。
	Token string `yaml:"token"`
}

type ServerConfig struct {
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"`
	Mode         string `yaml:"mode"`
	ReadTimeout  int    `yaml:"read_timeout"`
	WriteTimeout int    `yaml:"write_timeout"`
	// TrustedProxyCIDRs 可信代理网段（manage-service#64）：仅当连接来源
	// 落在这些网段时，X-Forwarded-For / X-Real-IP 才参与来源解析；默认
	// 空 = 不信任任何代理，来源恒取 TCP 对端地址（客户端自报头一律
	// 不采信，审计可溯源、不可伪造）。
	TrustedProxyCIDRs []string `yaml:"trusted_proxy_cidrs"`
}

// RPCConfig 对内 Kitex RPC 服务面配置（服务间调用面，与对外 HTTP 面分离）。
//
// 端口口径：集群内 RPC 统一 9090（HTTP 8080 另口）；端口为 0 时不启动 RPC 服务面
// （本地开发默认关闭，生产建议显式开启）。
type RPCConfig struct {
	// Enabled 是否启用对内 RPC 服务面。
	Enabled bool `yaml:"enabled"`
	// Host RPC 监听地址。
	Host string `yaml:"host"`
	// Port RPC 监听端口（缺省 9090）。
	Port int `yaml:"port"`
	// Timeout RPC 服务端处理超时（秒，0 = 不限制）。
	Timeout int `yaml:"timeout"`
}

// NNSConfig 服务注册与发现配置（oekit NNS 门面，provider = Nacos）。
//
// NNS 负责「注册自己 + 按名发现他人」；配置中心（Nacos dataId）不在本结构内
// —— 两者是不同职责，见 registry/nacos 的配置源。
type NNSConfig struct {
	// Enabled 是否启用 NNS（关闭时仅用静态回退地址发现依赖）。
	Enabled bool
	// MockMode 本地开发模式：零 Nacos 依赖（发现走 mock）。
	MockMode bool
	// Namespace 注册中心命名空间（按环境隔离，如 dev / prod）。
	Namespace string
	// Group 注册中心分组（空 = DEFAULT_GROUP）。
	Group string
	// ServerAddr Nacos 地址（host:port）。
	ServerAddr string
	// DepServices 依赖服务名列表（启动时订阅其实例变更）。
	DepServices []string
	// StaticInstances 静态实例兜底（服务名 → 实例列表），注册中心不可用时降级使用。
	StaticInstances map[string][]NNSInstanceConfig
}

// NNSInstanceConfig 静态实例项。
type NNSInstanceConfig struct {
	IP   string
	Port uint64
}

// DefaultSQLMaxOpenConns 是单进程的 MySQL / PostgreSQL 上限。
// 三副本加一个滚动替换实例最多 80 个连接，仍需按共享库实际预算调整。
const DefaultSQLMaxOpenConns = 20

type DatabaseConfig struct {
	Driver string `yaml:"driver"`
	Host   string `yaml:"host"`
	Port   int    `yaml:"port"`
	User   string `yaml:"user"`
	// Password 敏感值只走 env/本地（yaml:"-"：远程 dataId 结构性无法覆盖）。
	Password     string `yaml:"-"`
	DBName       string `yaml:"db_name"`
	SSLMode      string `yaml:"ssl_mode"`
	MaxOpenConns int    `yaml:"max_open_conns"`
}

// parseNNSStaticInstances 解析静态实例兜底配置。
//
// 形态：NNS_STATIC_INSTANCES="svc-a=10.0.0.1:9090,10.0.0.2:9090;svc-b=10.0.0.3:9090"
//
//	—— 服务名=实例列表（逗号分隔），多服务用分号分隔。
//
// 解析失败（格式非法 / 端口缺失）的条目**跳过并保留其余**——静态实例只是
// 注册中心不可用时的兜底，一条坏配置不应让整个进程起不来。
func parseNNSStaticInstances(raw string) map[string][]NNSInstanceConfig {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string][]NNSInstanceConfig{}
	for _, svc := range strings.Split(raw, ";") {
		svc = strings.TrimSpace(svc)
		if svc == "" {
			continue
		}
		name, insts, ok := strings.Cut(svc, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			continue
		}
		var list []NNSInstanceConfig
		for _, item := range strings.Split(insts, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			host, portStr, ok := strings.Cut(item, ":")
			if !ok || host == "" || portStr == "" {
				continue
			}
			port, err := strconv.ParseUint(strings.TrimSpace(portStr), 10, 64)
			if err != nil || port == 0 {
				continue
			}
			list = append(list, NNSInstanceConfig{IP: strings.TrimSpace(host), Port: port})
		}
		if len(list) > 0 {
			out[name] = list
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (c *DatabaseConfig) DSN() string {
	switch c.Driver {
	case "mysql":
		return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=True&loc=Local",
			c.User, c.Password, c.Host, c.Port, c.DBName)
	case "postgres":
		return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
			c.Host, c.Port, c.User, c.Password, c.DBName, c.SSLMode)
	case "sqlite":
		return c.DBName
	default:
		return ""
	}
}

type RedisConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	// Password 敏感值只走 env/本地（yaml:"-"）。
	Password string `yaml:"-"`
	DB       int    `yaml:"db"`
	// SentinelAddrs / MasterName 非空时走 Sentinel 故障转移客户端
	//（REDIS_SENTINEL_ADDRS 逗号分隔、REDIS_MASTER_NAME），忽略 Host/Port。
	SentinelAddrs []string `yaml:"-"`
	MasterName    string   `yaml:"-"`
}

func (c *RedisConfig) Addr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// UseSentinel 是否配置为 Redis Sentinel 模式。
func (c *RedisConfig) UseSentinel() bool {
	return c != nil && len(c.SentinelAddrs) > 0 && strings.TrimSpace(c.MasterName) != ""
}

type LogConfig struct {
	Level      string `yaml:"level"`
	Filename   string `yaml:"filename"`
	MaxSize    int    `yaml:"max_size"`
	MaxBackups int    `yaml:"max_backups"`
	MaxAge     int    `yaml:"max_age"`
	Compress   bool   `yaml:"compress"`
}

type AppConfig struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
}

// AgentConfig 控制受管节点（agent）的在线判定与接入鉴权。
type AgentConfig struct {
	// OfflineThresholdSec 超过该秒数没有心跳即视为离线；缺省 180。
	OfflineThresholdSec int `yaml:"offline_threshold_sec"`
	// RegisterToken 共享注册令牌（Deprecated：注册场景请改用一次性注册令牌）。
	// 非空时仍可用于存量 agent 的心跳等接入端点（X-Agent-Token）；注册路径是否
	// 接受它由 OnetimeTokenOnly 决定（release 缺省拒绝，见下）。
	// 敏感值只走 env/本地（yaml:"-"）。
	RegisterToken string `yaml:"-"`
	// OnetimeTokenOnly 为 true 时注册端点只接受一次性注册令牌（mrt_ 前缀），
	// 共享令牌注册路径关闭——长期共享凭据泄露后无法像一次性令牌那样自然收敛。
	// release 模式缺省 true，debug 缺省 false；AGENT_ONETIME_TOKEN_ONLY 显式覆盖。
	OnetimeTokenOnly bool `yaml:"onetime_token_only"`
	// HTTPListenAddr 非空时额外监听一个 agent 专用 HTTP(S) 端口（只暴露 agent 接入端点）。
	HTTPListenAddr string `yaml:"http_listen_addr"`
	// TLSCertFile / TLSKeyFile 非空时 agent 监听器启用 TLS。
	TLSCertFile string `yaml:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file"`
	// ClientCAFile 非空时启用客户端证书校验（mTLS）。
	ClientCAFile string `yaml:"client_ca_file"`
	// RequireClientCert 为 true 时强制要求并校验客户端证书；否则仅在提供时校验。
	RequireClientCert bool `yaml:"require_client_cert"`
	// TCPRequireCert 为 true 时旧 TCP 监听器强制客户端证书。
	TCPRequireCert bool `yaml:"tcp_require_cert"`
	// MTLSCAFile / MTLSCAKeyFile 非空时，注册响应会为 agent 签发客户端证书（CN=agent_id）。
	MTLSCAFile       string `yaml:"mtls_ca_file"`
	MTLSCAKeyFile    string `yaml:"mtls_ca_key_file"`
	MTLSCertTTLHours int    `yaml:"mtls_cert_ttl_hours"`
	// TokenTTLHours per-agent 接入令牌（X-Agent-Token）有效期（小时）；
	// 0 = 不过期（缺省，存量行为）。>0 时新注册/轮换的令牌写入过期时间，
	// 到期后心跳等接入请求 401，节点需重新注册轮换——agent 侧自动轮换
	// 未上线前缺省关闭，避免存量节点在 TTL 到点集体断连（issue #34）。
	TokenTTLHours int `yaml:"token_ttl_hours"`
	// TokenCacheTTLSec per-agent 令牌鉴权缓存的条目 TTL（秒，issue #95）；
	// 缺省 0 = 关闭（行为与不缓存逐字节一致）。开启后 token hash →
	// (agent_id, status, 过期时间) 进程内缓存，终端轮询等高频接入面命中
	// 免查库；吊销 / 禁用 / 注册轮换令牌经代际计数器立即失效（本进程）。
	// 多副本部署下其他副本的失效最多滞后一个 TTL（建议 30~60）。
	TokenCacheTTLSec int `yaml:"token_cache_ttl_sec"`
	// HTTPMaxBodyBytes agent 专用监听器的请求体上限（字节，issue #102）；
	// 缺省 0 = 沿用全局上限（物料单文件上限）。agent 面最大合法载荷是
	// plugin-data（20 MiB 量级），部署显式配置（建议 32 MiB）可把节点直连
	// 面的内存暴露收口到该值。
	HTTPMaxBodyBytes int64 `yaml:"http_max_body_bytes"`
}

// TerminalConfig 远程终端控制面行为（issue #95/#96）。
type TerminalConfig struct {
	// LongPollEnabled 开启 agent 拉取端点的长轮询（TERMINAL_LONG_POLL_ENABLED）；
	// 缺省 false = 行为与现状一致（拉空即返回）。开启后 GET
	// /agents/:id/terminal-work 接受 wait_ms（上限 25s）：拉空时挂起等待
	// 本进程内「新会话 / 新输入」唤醒事件（每秒兜底查库，兼容多副本）。
	LongPollEnabled bool `yaml:"long_poll_enabled"`
	// RetentionDays 终端输入/输出与会话记录保留天数
	//（TERMINAL_RETENTION_DAYS）；缺省 7（与原常量一致）。
	RetentionDays int `yaml:"retention_days"`
	// IdleTimeoutMin 会话空闲自动关闭窗口（分钟，TERMINAL_IDLE_TIMEOUT_MIN）；
	// 缺省 30（与原常量一致）。空闲口径 = 浏览器输出轮询的停更时长
	//（issue #96：agent 持续回传输出不再把无人会话「保活」）。
	IdleTimeoutMin int `yaml:"idle_timeout_min"`
	// LegacyAuthz 回退到旧会话鉴权口径（TERMINAL_LEGACY_AUTHZ，缺省
	// false）：true 时 Input/Output/Close 恢复「项目成员即可」，false 时
	// 只有会话属主（或超管代管）可以操作（issue #96）。
	LegacyAuthz bool `yaml:"legacy_authz"`
}

// RelayConfig 中继证书签发能力开关（manage-service#81）。
//
// 缺省关闭：关闭时签发/续签/吊销 API 不可用、页面只保留手工路径模式，
// 行为与 r32 一致，不生成证书、不落盘、不产生任何额外序列。
type RelayConfig struct {
	// CertIssuanceEnabled 总开关（env RELAY_CA_ISSUE_ENABLED，默认 false）。
	CertIssuanceEnabled bool `yaml:"cert_issuance_enabled"`
	// CertTTLHours 控制面签发的中继节点证书有效期（小时）；缺省 168（7 天）。
	CertTTLHours int `yaml:"cert_ttl_hours"`
	// ACLEnabled 中继访问控制总开关（env RELAY_ACL_ENABLED，默认 false）。
	ACLEnabled bool `yaml:"acl_enabled"`
	// AuditEnabled 中继 OPEN 审计总开关（env RELAY_AUDIT_ENABLED，默认 false）。
	AuditEnabled bool `yaml:"audit_enabled"`
	// AuditRetentionDays OPEN 审计保留天数（env RELAY_AUDIT_RETENTION_DAYS，默认 7）。
	AuditRetentionDays int `yaml:"audit_retention_days"`
	// IngressEnabled manage-service 内置中继入口总开关（env RELAY_INGRESS_ENABLED，默认 false）。
	IngressEnabled bool `yaml:"ingress_enabled"`
}

// AuthConfig 控制台登录与令牌。
type AuthConfig struct {
	// JWTSecret 签名密钥；为空时使用开发密钥并在启动时告警。
	// 敏感值只走 env/本地（yaml:"-"）。
	JWTSecret string `yaml:"-"`
	// TokenTTLHours 令牌有效期（小时）；缺省 24。
	TokenTTLHours int `yaml:"token_ttl_hours"`
	// AdminInitialPassword 首次启动创建 admin 时的密码；为空时用 admin123 并告警。
	// 敏感值只走 env/本地（yaml:"-"）。
	AdminInitialPassword string `yaml:"-"`
	// LoginLockoutThreshold 登录防爆破：窗口内失败次数阈值（达阈值进入短时
	// 锁定回合，此前每次失败另有 1s/2s/4s… 递增延迟）；缺省 10（issue #71，
	// 旧缺省 5 对误输过于敏感），0 用缺省。
	LoginLockoutThreshold int `yaml:"login_lockout_threshold"`
	// LoginLockoutWindowMinutes 失败计数滑窗（分钟）；缺省 10。
	LoginLockoutWindowMinutes int `yaml:"login_lockout_window_minutes"`
	// LoginLockoutDurationMinutes 首个锁定回合的时长（分钟）；缺省 1（60 秒）。
	// 后续回合按 5×/15 分钟阶梯升级，15 分钟档只留给 24 小时内屡犯账号
	//（issue #71）；锁定回合不拦截正确密码登录。
	LoginLockoutDurationMinutes int `yaml:"login_lockout_duration_minutes"`
	// Cookie 会话（issue #3 / manage-frontend#3 后端配套）：HttpOnly Cookie +
	// CSRF 双提交。默认关闭，前端切 VITE_AUTH_MODE=cookie 时由部署侧打开。
	Cookie AuthCookieConfig `yaml:"cookie"`
	// OIDC RP 单点登录（issue #23）：平台统一身份接入；缺省关闭
	// （AUTH_OIDC_ENABLED 未开 = 登录面零变化，本地口令回落不受影响）。
	OIDC AuthOIDCConfig `yaml:"oidc"`
}

// AuthOIDCConfig OIDC RP 登录（authorization code + PKCE）。
// 对应 AUTH_OIDC_* 环境变量。
type AuthOIDCConfig struct {
	// Enabled 总开关；缺省 false。对应 AUTH_OIDC_ENABLED。
	Enabled bool `yaml:"enabled"`
	// IssuerURL IdP issuer（discovery 文档 = issuer + /.well-known/openid-configuration）。
	// 对应 AUTH_OIDC_ISSUER_URL。
	IssuerURL string `yaml:"issuer_url"`
	// ClientID / ClientSecret RP 凭据。对应 AUTH_OIDC_CLIENT_ID / _SECRET。
	// ClientSecret 敏感值只走 env/本地（yaml:"-"，issue #21 判据 4）。
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"-"`
	// RedirectURL 回调地址（须与 IdP 侧登记一致）。对应 AUTH_OIDC_REDIRECT_URL。
	// 配置后为唯一回调地址（单入口/统一域名形态）；留空时按 PublicOrigins 白名单
	// 从登录请求 origin 推导 <origin>/api/v1/auth/oidc/callback。
	RedirectURL string `yaml:"redirect_url"`
	// PublicOrigins 允许作为 OIDC 登录入口的 origin 白名单（逗号分隔，如
	// https://console.example.com）；仅在 RedirectURL 未配置时生效。
	// 对应 AUTH_OIDC_PUBLIC_ORIGINS。
	PublicOrigins []string `yaml:"public_origins"`
	// Scopes 授权范围；缺省 openid,profile,email。对应 AUTH_OIDC_SCOPES。
	Scopes []string `yaml:"scopes"`
	// EmailClaim 取邮箱的 claim 名（用于 JIT 用户名/展示与可选绑定）；缺省 email。
	// 对应 AUTH_OIDC_EMAIL_CLAIM。
	EmailClaim string `yaml:"email_claim"`
	// LinkByEmail 是否允许首次 OIDC 登录按 email 自动绑定已有本地账号；
	// 缺省 false（zeus 不声明 email 已验证，默认只走 sub 绑定或 JIT 建普通用户）。
	// 开启时也只允许绑定普通 active 账号（超管/已绑其他 sub/禁用账号拒绝）。
	// 对应 AUTH_OIDC_LINK_BY_EMAIL。
	LinkByEmail bool `yaml:"link_by_email"`
	// LoginRedirectURL 登录成功后浏览器跳转目标（hash 路由站内路径）；缺省 "/manage/workbench"。
	// 对应 AUTH_OIDC_LOGIN_REDIRECT。
	LoginRedirectURL string `yaml:"login_redirect"`
	// PostLogoutRedirectURL 向 zeus 登记的 post_logout_redirect_uri：必须
	// 无 fragment（zeus ValidRedirect 拒绝 #），指向本服务的登出中转端点
	// <origin>/api/v1/auth/oidc/logout/callback；校验 state 后再 302 回控制台
	// 登录页 /#/manage/login。缺省按 RedirectURL 同源推导。
	// 对应 AUTH_OIDC_POST_LOGOUT_REDIRECT。
	PostLogoutRedirectURL string `yaml:"post_logout_redirect"`
}

// AuthCookieConfig 控制台 Cookie 会话（不透明会话 ID + 服务端存储，可吊销）。
// Cookie 属性契约与前端 src/manage/auth.ts / docs/auth-cookie-migration.md 一致。
type AuthCookieConfig struct {
	// Enabled 登录签发会话 Cookie 且控制台鉴权接受会话 Cookie；缺省 false
	// （storage 模式行为零变化）。对应 AUTH_COOKIE_ENABLED。
	Enabled bool `yaml:"enabled"`
	// SecureMode 会话 Cookie 的 Secure 属性：auto（缺省，跟随请求 scheme：
	// TLS 直连或 X-Forwarded-Proto=https 反代均视为 HTTPS）| always | never。
	// 对应 AUTH_COOKIE_SECURE。
	SecureMode string `yaml:"secure"`
	// SameSite 会话 Cookie 的 SameSite 属性：lax（缺省）| strict | none
	// （none 会强制 Secure，否则现代浏览器丢弃 Cookie）。对应 AUTH_COOKIE_SAMESITE。
	SameSite string `yaml:"same_site"`
	// IdleMinutes 空闲滑动超时（分钟），超时即服务端吊销；缺省 30。
	// 对应 AUTH_COOKIE_IDLE_MINUTES。
	IdleMinutes int `yaml:"idle_minutes"`
	// MaxHours 绝对过期（小时，自登录起算），到点即服务端吊销；缺省 12。
	// 同时是会话 Cookie 的浏览器侧 Max-Age。对应 AUTH_COOKIE_MAX_HOURS。
	MaxHours int `yaml:"max_hours"`
	// TouchIntervalSec 会话滑动续期的最小写入间隔（秒）：窗口内的请求跳过
	// UPDATE（空闲超时是分钟级，精度足够）。Cookie 模式此前每个控制台请求
	// 都写一次库，与 agent 写路径抢 SQLite 写锁（issue #100）。缺省 60；
	// <=0 = 每请求续期（旧行为）。吊销不受影响：会话行已删时 Get 即拒绝。
	// 对应 AUTH_SESSION_TOUCH_INTERVAL_SEC。
	TouchIntervalSec int `yaml:"touch_interval_sec"`
	// CSRFEnabled 双提交校验开关：写方法校验 X-CSRF-Token 与 csrf_token
	// Cookie、且与会话存储的令牌一致；缺省 true。对应 AUTH_COOKIE_CSRF_ENABLED。
	CSRFEnabled bool `yaml:"csrf_enabled"`
	// CSRFExemptPaths CSRF 校验豁免路径（精确匹配，CSV）；缺省仅
	// /api/v1/auth/login（登录本身无会话，天然在豁免面内）。对应
	// AUTH_COOKIE_CSRF_EXEMPT。GET/HEAD/OPTIONS 一律豁免。
	CSRFExemptPaths []string `yaml:"csrf_exempt_paths"`
}

// RepositoryConfig 控制私有软件仓库的镜像存储、发布与 GPG 签名。
type RepositoryConfig struct {
	// PublishRoot 包体与发布版本的落盘根目录；缺省 ./data/publish。
	PublishRoot string `yaml:"publish_root"`
	// PublicBaseURL 节点访问控制面仓库的基地址（如 http://10.0.0.5:8080）；
	// 为空时按请求的 scheme/host 推导，适合控制台手工复制配置的场景。
	PublicBaseURL string `yaml:"public_base_url"`
	// SigningKeyFile ASCII-armored OpenPGP 私钥路径；为空 = 发布不签名。
	SigningKeyFile string `yaml:"signing_key_file"`
	// SigningKeyPassphrase 私钥口令；明文私钥留空。
	// 敏感值只走 env/本地（yaml:"-"）。
	SigningKeyPassphrase string `yaml:"-"`
	// SigningKeyName 公钥名/密钥标识，用于 RPM-GPG-KEY-<name>；缺省 manage-service。
	SigningKeyName string `yaml:"signing_key_name"`
	// MaxPackageBytes 单个包体上限；缺省 2 GiB。
	MaxPackageBytes int64 `yaml:"max_package_bytes"`
	// DownloadWorkers 同步时的并发下载数；缺省 4。
	DownloadWorkers int `yaml:"download_workers"`
	// RevisionKeep 自动保留最近多少个发布版本；0 表示关闭自动回收（缺省 10）。
	RevisionKeep int `yaml:"revision_keep"`
	// NodeCAFile 远程仓库节点 HTTPS 的 CA 文件；为空时使用系统根证书。
	NodeCAFile string `yaml:"node_ca_file"`
	// NodeClientCertFile / NodeClientKeyFile 访问远程仓库节点的 mTLS 客户端证书。
	NodeClientCertFile string `yaml:"node_client_cert_file"`
	NodeClientKeyFile  string `yaml:"node_client_key_file"`
	// NodeInsecureSkipVerify 跳过远程节点证书校验（仅测试/自签临时环境）。
	NodeInsecureSkipVerify bool `yaml:"node_insecure_skip_verify"`
	// LockMode 仓库控制面互斥实现：database（缺省，数据库租约 + fencing token，
	// 多副本安全）或 standalone（进程内 KeyedMutex，单副本部署省一次 DB 写）。
	LockMode string `yaml:"lock_mode"`
	// LocalWorkers 本地长任务执行池并发上限（issue #11）：本地存储仓库的
	// sync/publish 在 API 进程内执行时的独立限流（与 DownloadWorkers 独立），
	// 池满显式 429；缺省 2。
	LocalWorkers int `yaml:"local_workers"`
}

// ArtifactConfig 控制运维物料 CAS 存储。
type ArtifactConfig struct {
	// Root 物料落盘根目录；缺省 ./data/artifacts。
	Root string `yaml:"root"`
	// MaxBytes 单文件上限；缺省 2 GiB。
	MaxBytes int64 `yaml:"max_bytes"`
	// ChunkBytes 分片上传的默认分片大小；缺省 8 MiB。
	ChunkBytes int64 `yaml:"chunk_bytes"`
	// RetentionHours 节点侧制品的保留小时数（issue #53）：诊断 profiling 制品 /
	// file_pull 物料过期后由清理器删除（行 + CAS 文件）。缺省 168（7 天）；
	// 0 表示不自动清理（人工上传的运维物料本就不带过期时刻）。
	RetentionHours int `yaml:"retention_hours"`
	// UploadGraceHours 分片上传会话的空闲宽限小时数（issue #53）：超过该时间
	// 没有新分片的会话视为中断，清理其临时分片与行（孤儿制品）。缺省 24；
	// 0 表示不清理停滞会话。
	UploadGraceHours int `yaml:"upload_grace_hours"`
}

// BlobConfig 控制 manage-service 文件型数据（运维物料 / AI 附件 / agent 发布物）
// 的存储后端：local（缺省，本地目录）或 s3（S3 兼容对象存储）。
//
// 切换后端只影响新写入的位置：库里旧的本地绝对路径引用仍按本地文件读取。
type BlobConfig struct {
	// Driver 存储后端：local（缺省）| s3。对应 BLOB_DRIVER。
	Driver string `yaml:"driver"`
	// S3 S3 兼容对象存储的连接参数（Driver=s3 时生效）。
	S3 S3Config `yaml:"s3"`
}

// S3Config 是 S3 兼容对象存储（MinIO / 云厂商 S3 兼容端点等）的连接参数。
type S3Config struct {
	// Endpoint 服务端点（含 scheme），如 http://minio:9000。对应 BLOB_S3_ENDPOINT。
	Endpoint string `yaml:"endpoint"`
	// Region 签名区域；自建实现随便填，缺省 us-east-1。对应 BLOB_S3_REGION。
	Region string `yaml:"region"`
	// Bucket 写入的桶名；读取按引用里的桶名（s3://bucket/key）。
	// 对应 BLOB_S3_BUCKET。
	Bucket string `yaml:"bucket"`
	// AccessKey / SecretKey 静态凭据；都留空时走 SDK 默认凭据链（环境 / IAM）。
	// AccessKey 对应 BLOB_S3_ACCESS_KEY；SecretKey 是敏感值，只走 env/本地
	// （yaml:"-"，远程 dataId 结构性无法覆盖）。
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"-"`
	// Prefix 桶内全局前缀（可选），各组件再拼自己的前缀（artifacts /
	// ai-attachments / releases）。对应 BLOB_S3_PREFIX。
	Prefix string `yaml:"prefix"`
	// UsePathStyle 用 path-style 访问（MinIO 等自建实现通常需要）；缺省 true。
	// 对应 BLOB_S3_USE_PATH_STYLE。
	UsePathStyle bool `yaml:"use_path_style"`
	// InsecureSkipVerify 跳过 TLS 证书校验（自签证书的临时环境）；缺省 false。
	// 对应 BLOB_S3_INSECURE_SKIP_VERIFY。
	InsecureSkipVerify bool `yaml:"insecure_skip_verify"`
}

// DiagnosisConfig 远程内核诊断任务的执行约束（issue #9）。
type DiagnosisConfig struct {
	// DefaultDurationSec 采样时长缺省值；缺省 60。
	DefaultDurationSec int `yaml:"default_duration_sec"`
	// MaxDurationSec 单次诊断时长上限（可配置）；缺省 600。
	MaxDurationSec int `yaml:"max_duration_sec"`
	// MaxEvidenceBytes 内联结构化证据的字节上限，超出要求走制品分片上传；
	// 缺省 256 KiB（与命令 stdout 截断上限同量级）。
	MaxEvidenceBytes int64 `yaml:"max_evidence_bytes"`
	// ResultTTLHours 诊断制品（火焰图等）的下载保障窗口；缺省 72。
	ResultTTLHours int `yaml:"result_ttl_hours"`
	// LeaseGraceSec 租约收割宽限：领取后 duration+grace 内无回传即落
	// unknown 并派发卸载指令；缺省 120。
	LeaseGraceSec int `yaml:"lease_grace_sec"`
	// PendingTTLMinutes 未领取超时：创建后超过该窗口仍无人领取即失败
	// （探针从未挂载，无副作用）；缺省 60。
	PendingTTLMinutes int `yaml:"pending_ttl_minutes"`
}

// ReleaseConfig 是 agent 自助升级（self-update）的清单与制品发布面。
type ReleaseConfig struct {
	// Dir 存放 manifest-<channel>.json 与制品文件；缺省 ./data/releases。
	Dir string `yaml:"dir"`
	// MaxArtifactBytes 单制品上限；缺省 512 MiB。
	MaxArtifactBytes int64 `yaml:"max_artifact_bytes"`
	// MaxManifestBytes 清单上限；缺省 1 MiB。
	MaxManifestBytes int64 `yaml:"max_manifest_bytes"`
}

// MetricConfig 控制节点指标采样点的保留策略。
type MetricConfig struct {
	// RetentionHours 采样点保留小时数；0 表示不自动清理，缺省 720（30 天）。
	RetentionHours int `yaml:"retention_hours"`
	// RawRetentionHours 原始样本保留小时数（轻量分层，简易监控去 ClickHouse）：
	// 原始样本只保留该窗口，更早的数据读 metric_rollups（5m/1h 汇总）。
	// 缺省 48；0 = 禁用分层（原始样本按 retention_hours 全量保留，rollup 照常生成）。
	RawRetentionHours int `yaml:"raw_retention_hours"`
	// PurgeRolledUpRaw 仅控制原始行提前清理。未配置时沿用 raw_retention_hours 的分层行为。
	PurgeRolledUpRaw *bool `yaml:"-"`
	// RollupIntervalSec rollup worker 的巡检周期（秒）；缺省 60，最小 30。
	RollupIntervalSec int `yaml:"rollup_interval_sec"`
}

// PluginDataConfig 控制旧 agent 插件数据（sysinfo_collector / os_monitor）的保留与上限。
type PluginDataConfig struct {
	// RetentionHours 插件数据保留小时数；0 表示不自动清理，缺省 168（7 天）。
	RetentionHours int `yaml:"retention_hours"`
	// MaxPayloadBytes 单次插件上报上限；缺省 20 MiB。
	MaxPayloadBytes int64 `yaml:"max_payload_bytes"`
}

// BPFTelemetryConfig 控制 bpf-event/v1 遥测（eBPF 直方图 / 内核事件）摄取（issue #8）。
type BPFTelemetryConfig struct {
	// HistoryWindowHours 接受的历史补发窗口（小时）。observed_at 早于
	// now-窗口 的批次按 stale 质量落库（保留原始时间，供审计取证）；
	// 缺省 24h——节点断链后从磁盘 spool 补发的场景由该窗口覆盖。
	HistoryWindowHours int `yaml:"history_window_hours"`
	// RetentionHours 直方图/事件保留小时数；0 表示不自动清理，缺省 720（30 天）。
	RetentionHours int `yaml:"retention_hours"`
	// MaxItemsPerPayload 单批直方图/事件条数上限；缺省 1000（与节点侧
	// 批量分片对齐，超限整批拒收并计数）。
	MaxItemsPerPayload int `yaml:"max_items_per_payload"`
	// RollupEnabled 启用存储层降采样（issue #44）；缺省开启。关闭后只写
	// 原始层，长窗口查询无 rollup 可用（退化为原始层查询）。
	RollupEnabled bool `yaml:"rollup_enabled"`
	// Rollup1mRetentionHours 1 分钟粒度层保留小时数；缺省 720（30 天）。
	Rollup1mRetentionHours int `yaml:"rollup_1m_retention_hours"`
	// Rollup5mRetentionHours 5 分钟粒度层保留小时数；缺省 2160（90 天）。
	Rollup5mRetentionHours int `yaml:"rollup_5m_retention_hours"`
	// Rollup1hRetentionHours 1 小时粒度层保留小时数；缺省 4320（180 天）。
	Rollup1hRetentionHours int `yaml:"rollup_1h_retention_hours"`
}

// CommandConfig 控制命令助手的超时、输出上限与等待下发时长。
type CommandConfig struct {
	// DefaultTimeoutSec 新建自定义命令的默认超时；缺省 120。
	DefaultTimeoutSec int `yaml:"default_timeout_sec"`
	// MaxTimeoutSec 单条命令允许的最大超时；缺省 900。
	MaxTimeoutSec int `yaml:"max_timeout_sec"`
	// MaxOutputBytes 单节点回传输出上限，超出截断；缺省 256 KiB。
	MaxOutputBytes int64 `yaml:"max_output_bytes"`
	// PendingTTLMinutes pending 记录等待 agent 拉取的最长时间；缺省 60。
	PendingTTLMinutes int `yaml:"pending_ttl_minutes"`
}

// AuditConfig 控制操作审计。旧控制面还会记录每次读请求（visit_raw_logs）；
// 新控制面默认只记写操作，读审计需显式开启。
type AuditConfig struct {
	ReadEnabled bool `yaml:"read_enabled"`
	// RetentionDays 审计日志保留天数，超期由后台任务分批清理；
	// 0 表示不自动清理（表会无限增长），缺省 180。
	RetentionDays int `yaml:"retention_days"`
}

// EventConfig 出站变更事件（issue #18）：Webhook 投递与巡检间隔。
// 对应 EVENT_* 环境变量（全部零值时运行侧取缺省，见 internal/app/event）。
type EventConfig struct {
	// DispatchIntervalSec 投递轮询间隔秒；缺省 5。
	DispatchIntervalSec int `yaml:"dispatch_interval_sec"`
	// MaxAttempts 单条投递最大尝试次数；缺省 8。
	MaxAttempts int `yaml:"max_attempts"`
	// RetryBaseSec 重试退避基数秒（指数退避，封顶 15 分钟）；缺省 5。
	RetryBaseSec int `yaml:"retry_base_sec"`
	// WebhookTimeoutSec 单次 webhook HTTP 超时秒；缺省 10。
	WebhookTimeoutSec int `yaml:"webhook_timeout_sec"`
	// AgentWatchIntervalSec 节点在线状态巡检间隔秒；缺省 30。
	AgentWatchIntervalSec int `yaml:"agent_watch_interval_sec"`
	// TaskWatchIntervalSec 任务终态巡检间隔秒；缺省 15。
	TaskWatchIntervalSec int `yaml:"task_watch_interval_sec"`
}

type TracingConfig struct {
	Endpoint   string  `yaml:"endpoint"`    // 如 tempo.zeus.svc:4317（grpc）或 http://tempo:4318（http）
	Protocol   string  `yaml:"protocol"`    // grpc（缺省）| http
	Insecure   bool    `yaml:"insecure"`    // 集群内无证书通常 true
	SampleRate float64 `yaml:"sample_rate"` // 0~1；>=1 或 0 均为全量
}

// IdempotencyConfig 业务写接口幂等键的保留语义（issue #29）。
// 无键请求不受影响（旧行为）；带 Idempotency-Key 的请求按此配置回放/过期。
type IdempotencyConfig struct {
	// RetentionHours 完成记录保留小时数（缺省 24）：过期后同键视为新请求。
	RetentionHours int `yaml:"retention_hours"`
}

// OTelExportConfig 控制指标（metric_samples）与内核事件（bpf_kernel_events）
// 的 OpenTelemetry 语义导出（issue #39，映射表见 docs/OTEL_EXPORT.md）。
// 缺省关闭：Enabled=false 时 bootstrap 不拉起任何导出协程（零行为变化）。
type OTelExportConfig struct {
	// Enabled 总开关；缺省 false（关闭）。
	Enabled bool `yaml:"enabled"`
	// Endpoint OTLP/HTTP 端点基址（不带 /v1/metrics、/v1/logs 路径）；
	// 缺省 http://127.0.0.1:4318（OTLP/HTTP 标准本地端口）。
	Endpoint string `yaml:"endpoint"`
	// IntervalSec 导出周期（秒）；缺省 30。
	IntervalSec int `yaml:"interval_sec"`
	// BatchSize 单个 OTLP 请求的最大行数（指标点 / 日志记录）；缺省 500。
	BatchSize int `yaml:"batch_size"`
	// QueueSize 有界发送队列深度（以批为单位）；队列满即丢弃该批并计数
	//（背压口径，见 internal/app/otelexport）；缺省 8。
	QueueSize int `yaml:"queue_size"`
	// TimeoutSec 单次 OTLP HTTP 请求超时（秒）；缺省 10。
	TimeoutSec int `yaml:"timeout_sec"`
}

// VerifyConfig 修复效果验证任务的窗口与 worker 节奏（issue #31）。
type VerifyConfig struct {
	// WorkerIntervalSec worker 采样轮询间隔（秒），缺省 15。
	WorkerIntervalSec int `yaml:"worker_interval_sec"`
	// BaselineWindowSec 修复前基线回看窗口（秒），缺省 600。
	BaselineWindowSec int `yaml:"baseline_window_sec"`
	// VerifyWindowSec 修复后验证回看窗口（秒），缺省 600。
	VerifyWindowSec int `yaml:"verify_window_sec"`
	// VerifyAfterSec 基线采样后延迟多久采验证窗（秒），缺省 300。
	VerifyAfterSec int `yaml:"verify_after_sec"`
}

// CoordinationConfig 周期入口（ticker）的多副本协调开关（issue #22）。
type CoordinationConfig struct {
	// Enabled 缺省 true：「创建副作用」类 ticker（告警评估 / 定时同步 /
	// 节点任务 requeue）走 leader_leases 领导门，非 leader 副本跳过本轮；
	// 关闭则全部副本各自执行（单副本回退语义）。
	// 幂等清扫类 ticker 不受此开关影响（始终 run-everywhere）。
	Enabled bool `yaml:"enabled"`
}

// Load 读取并校验配置；env 覆盖 YAML（12-factor）。
//
// 本地 YAML 底按以下顺序确定（环境变量始终优先，YAML 仅作缺省底）：
//   - 显式 CONFIG_PATH：以 oekit/core/config.LoadFile 读取该路径；文件不存在
//     或不可读时启动即报错（issue #133）——显式指定意味着「一定从这里读」，
//     卷挂载失败 / 路径拼错 / ConfigMap 未生效必须 fail-fast，不能静默降级
//     为默认配置；
//   - 未设 CONFIG_PATH：按 etc/ 约定调用 config.LoadBootstrap[fileConfig](env)，
//     依次尝试 etc/config.yaml、etc/config-{env}.yaml，env 取自 CONFIG_ENV
//     （缺省 local）；候选文件均不存在时视为可选，继续纯 env 启动。
//
// GlobalConfig 供 CLI/测试/框架读取（Init 后有效）。
var GlobalConfig *Config

// Init 兼容入口：可选 config 路径，成功后写入 GlobalConfig。
// InitWithDefault 兼容旧调用：仅加载默认配置。
func InitWithDefault() error {
	return Init()
}

func Init(configPaths ...string) error {
	if len(configPaths) > 0 && configPaths[0] != "" {
		_ = os.Setenv("CONFIG_PATH", configPaths[0])
	}
	cfg, err := Load()
	if err != nil {
		return err
	}
	GlobalConfig = cfg
	return nil
}

// anyConfigFileExists 报告 etc/ 约定下的任一候选配置文件是否存在。
// 候选与 oekit config.LoadBootstrap 的查找顺序一致：etc/config.yaml 优先，
// 其次 etc/config-{env}.yaml。
func anyConfigFileExists(env string) bool {
	for _, p := range []string{"etc/config.yaml", fmt.Sprintf("etc/config-%s.yaml", env)} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func Load() (*Config, error) {
	// 每次加载都从硬默认出发，再叠加本次 YAML：多次 Load 互不渗透。
	fileDefaults = pristineFileDefaults
	// fc 是本次实际加载的 YAML（候选文件缺失时为零值）。存量段落经
	// applyFileDefaults 写入 fileDefaults 缺省底；后补段落（fileConfig 尾部）
	// 在下方直接读 fc。
	var fc fileConfig
	// 本地 YAML 底：显式 CONFIG_PATH 缺失/不可读即报错（issue #133）；
	// 未设置时走 etc/ 约定，候选文件缺失仍视为可选。
	if path := config.Get("CONFIG_PATH"); path != "" {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("config: CONFIG_PATH=%s 不可读: %w（显式指定即要求存在，请检查挂载/路径）", path, err)
		}
		// 严格模式（issue #127）：fileConfig 已覆盖随仓分发的全部配置键
		// （etc/、deploy ConfigMap、样例），未知键直接拒载——拼错的键不再
		// 静默失效。
		if err := config.LoadFile(path, &fc, config.WithStrict()); err != nil {
			return nil, fmt.Errorf("load config file %s: %w", path, err)
		}
		applyFileDefaults(&fc)
	} else {
		env := strings.TrimSpace(config.Get("CONFIG_ENV"))
		if env == "" {
			env = "local"
		}
		// 严格模式（issue #127）：同上，未知键直接拒载。
		loaded, err := config.LoadBootstrap[fileConfig](env, config.WithStrict())
		if err != nil {
			// 仅当所有候选文件都不存在时才视为可选（纯 env 部署）；
			// 文件存在但解析失败必须启动即报错，不能静默降级。
			if anyConfigFileExists(env) {
				return nil, fmt.Errorf("load config file for env %s: %w", env, err)
			}
		} else if loaded != nil {
			fc = *loaded
			applyFileDefaults(&fc)
		}
	}

	enabledRedis := false
	if v, ok := config.GetBool("ENABLE_REDIS"); ok {
		enabledRedis = v
	}

	// NNS 依赖服务列表与静态实例：env 优先，YAML 兜底。
	depServices := splitCSV(config.Get("NNS_DEP_SERVICES"))
	if len(depServices) == 0 {
		depServices = fileDefaults.nnsDepServices
	}
	staticInstances := parseNNSStaticInstances(config.Get("NNS_STATIC_INSTANCES"))
	if len(staticInstances) == 0 {
		staticInstances = fileDefaults.nnsStatic
	}

	// 存储层降采样开关（issue #44）：缺省开启，env 或 YAML
	// bpf_telemetry.rollup_enabled: false 均可显式关闭。
	rollupEnabled := parseBoolDefault("BPF_ROLLUP_ENABLED", yamlBool(fc.BPFTelemetry.RollupEnabled, true))

	// YAML redis 段缺失时 db 取 0（与原 env 缺省一致）。
	var redisDB int
	if fc.Redis != nil {
		redisDB = fc.Redis.DB
	}
	cfg := &Config{
		Server: ServerConfig{
			Host: config.GetStringWithDefault("SERVER_HOST", fileDefaults.serverHost),
			Port: config.GetIntWithDefault("SERVER_PORT", fileDefaults.serverPort),
			// mode / read_timeout / write_timeout：YAML 缺省底（issue #127）。
			// mode 走 YAML 后，release 安全硬校验与 AGENT_ONETIME_TOKEN_ONLY
			// 推导对 YAML-only 部署同样生效。
			Mode: config.GetStringWithDefault("SERVER_MODE", firstNonEmpty(fileDefaults.serverMode, "debug")),
			// 读窗口需覆盖物料分片上传（默认 8MiB/片，弱网下 30s 不够）；
			// 写窗口需覆盖大文件下载与 AI SSE（最长 120s），0 = 不限制。
			ReadTimeout:  config.GetIntWithDefault("SERVER_READ_TIMEOUT", fileDefaults.serverReadTimeout),
			WriteTimeout: config.GetIntWithDefault("SERVER_WRITE_TIMEOUT", fileDefaults.serverWriteTimeout),
			// 可信代理网段（manage-service#64）：逗号分隔 CIDR 列表（如
			// ingress/nginx Pod 网段），env 优先、yaml server.trusted_proxy_cidrs
			// 兜底。空 = 不信任任何代理。
			TrustedProxyCIDRs: splitCIDRs(config.GetStringWithDefault("SERVER_TRUSTED_PROXY_CIDRS",
				strings.Join(fileDefaults.serverTrustedProxyCIDRs, ","))),
		},
		RPC: RPCConfig{
			// 默认关闭：RPC 面是服务间调用面，本地开发无需暴露。
			// 生产/集群环境用 RPC_ENABLED=true + RPC_PORT=9090 开启。
			Enabled: getBoolWithDefault("RPC_ENABLED", fileDefaults.rpcEnabled),
			Host:    config.GetStringWithDefault("RPC_HOST", firstNonEmpty(fileDefaults.rpcHost, "0.0.0.0")),
			Port:    config.GetIntWithDefault("RPC_PORT", firstNonZero(fileDefaults.rpcPort, 9090)),
			Timeout: config.GetIntWithDefault("RPC_TIMEOUT", fileDefaults.rpcTimeout),
		},
		NNS: NNSConfig{
			Enabled:         getBoolWithDefault("NNS_ENABLED", fileDefaults.nnsEnabled),
			MockMode:        getBoolWithDefault("NNS_MOCK_MODE", fileDefaults.nnsMockMode),
			Namespace:       config.GetStringWithDefault("NNS_NAMESPACE", fileDefaults.nnsNamespace),
			Group:           config.GetStringWithDefault("NNS_GROUP", fileDefaults.nnsGroup),
			ServerAddr:      config.GetStringWithDefault("NNS_SERVER_ADDR", fileDefaults.nnsServerAddr),
			DepServices:     depServices,
			StaticInstances: staticInstances,
		},
		Database: DatabaseConfig{
			Driver:   config.GetStringWithDefault("DB_DRIVER", fileDefaults.dbDriver),
			Host:     config.GetStringWithDefault("DB_HOST", fileDefaults.dbHost),
			Port:     config.GetIntWithDefault("DB_PORT", fileDefaults.dbPort),
			User:     config.GetStringWithDefault("DB_USER", fileDefaults.dbUser),
			Password: config.GetStringWithDefault("DB_PASSWORD", fileDefaults.dbPassword),
			DBName:   config.GetStringWithDefault("DB_NAME", fileDefaults.dbName),
			SSLMode:  config.GetStringWithDefault("DB_SSL_MODE", yamlString(fc.Database.SSLMode, "disable")),
		},
		Log: LogConfig{
			Level:      config.GetStringWithDefault("LOG_LEVEL", fileDefaults.logLevel),
			Filename:   config.GetStringWithDefault("LOG_FILENAME", fileDefaults.logFilename),
			MaxSize:    config.GetIntWithDefault("LOG_MAX_SIZE", fileDefaults.logMaxSize),
			MaxBackups: config.GetIntWithDefault("LOG_MAX_BACKUPS", fileDefaults.logMaxBackups),
			MaxAge:     config.GetIntWithDefault("LOG_MAX_AGE", fileDefaults.logMaxAge),
			Compress:   fileDefaults.logCompress,
		},
		App: AppConfig{
			Name:    config.GetStringWithDefault("APP_NAME", fileDefaults.appName),
			Version: config.GetStringWithDefault("APP_VERSION", yamlString(fc.App.Version, "1.0.0")),
		},
		Agent: AgentConfig{
			OfflineThresholdSec: config.GetIntWithDefault("AGENT_OFFLINE_THRESHOLD_SEC", fileDefaults.agentOfflineThresholdSec),
			RegisterToken:       config.GetStringWithDefault("AGENT_REGISTER_TOKEN", fileDefaults.agentRegisterToken),
			HTTPListenAddr:      config.GetStringWithDefault("AGENT_HTTP_LISTEN_ADDR", fileDefaults.agentHTTPListenAddr),
			TLSCertFile:         config.GetStringWithDefault("AGENT_TLS_CERT_FILE", fileDefaults.agentTLSCertFile),
			TLSKeyFile:          config.GetStringWithDefault("AGENT_TLS_KEY_FILE", fileDefaults.agentTLSKeyFile),
			ClientCAFile:        config.GetStringWithDefault("AGENT_CLIENT_CA_FILE", fileDefaults.agentClientCAFile),
			RequireClientCert:   parseBoolDefault("AGENT_REQUIRE_CLIENT_CERT", fileDefaults.agentRequireClientCert),
			TCPRequireCert:      parseBoolDefault("AGENT_TCP_REQUIRE_CERT", fc.Agent.TCPRequireCert),
			MTLSCAFile:          config.GetStringWithDefault("AGENT_MTLS_CA_FILE", fileDefaults.agentMTLSCAFile),
			MTLSCAKeyFile:       config.GetStringWithDefault("AGENT_MTLS_CA_KEY_FILE", fileDefaults.agentMTLSCAKeyFile),
			MTLSCertTTLHours:    config.GetIntWithDefault("AGENT_MTLS_CERT_TTL_HOURS", fileDefaults.agentMTLSCertTTLHours),
			TokenTTLHours:       config.GetIntWithDefault("AGENT_TOKEN_TTL_HOURS", fileDefaults.agentTokenTTLHours),
			TokenCacheTTLSec:    config.GetIntWithDefault("AGENT_TOKEN_CACHE_TTL_SEC", fc.Agent.TokenCacheTTLSec),
			HTTPMaxBodyBytes:    parseInt64Default("AGENT_HTTP_MAX_BODY_BYTES", fc.Agent.HTTPMaxBodyBytes),
		},
		Relay: RelayConfig{
			CertIssuanceEnabled: parseBoolDefault("RELAY_CA_ISSUE_ENABLED", fileDefaults.relayCertIssuanceEnabled),
			CertTTLHours:        config.GetIntWithDefault("RELAY_CERT_TTL_HOURS", fileDefaults.relayCertTTLHours),
			ACLEnabled:          parseBoolDefault("RELAY_ACL_ENABLED", fileDefaults.relayACLEnabled),
			AuditEnabled:        parseBoolDefault("RELAY_AUDIT_ENABLED", fileDefaults.relayAuditEnabled),
			AuditRetentionDays:  config.GetIntWithDefault("RELAY_AUDIT_RETENTION_DAYS", fileDefaults.relayAuditRetentionDays),
			IngressEnabled:      parseBoolDefault("RELAY_INGRESS_ENABLED", fileDefaults.relayIngressEnabled),
		},
		Auth: AuthConfig{
			JWTSecret:                   config.GetStringWithDefault("AUTH_JWT_SECRET", fileDefaults.authJWTSecret),
			TokenTTLHours:               config.GetIntWithDefault("AUTH_TOKEN_TTL_HOURS", fileDefaults.authTokenTTLHours),
			AdminInitialPassword:        config.GetStringWithDefault("ADMIN_INITIAL_PASSWORD", fileDefaults.authAdminInitialPassword),
			LoginLockoutThreshold:       config.GetIntWithDefault("AUTH_LOGIN_LOCKOUT_THRESHOLD", fileDefaults.authLoginLockoutThreshold),
			LoginLockoutWindowMinutes:   config.GetIntWithDefault("AUTH_LOGIN_LOCKOUT_WINDOW_MIN", fileDefaults.authLoginLockoutWindowMin),
			LoginLockoutDurationMinutes: config.GetIntWithDefault("AUTH_LOGIN_LOCKOUT_DURATION_MIN", fileDefaults.authLoginLockoutDurationMin),
			Cookie: AuthCookieConfig{
				Enabled:          parseBoolDefault("AUTH_COOKIE_ENABLED", fileDefaults.authCookieEnabled),
				SecureMode:       config.GetStringWithDefault("AUTH_COOKIE_SECURE", fileDefaults.authCookieSecureMode),
				SameSite:         config.GetStringWithDefault("AUTH_COOKIE_SAMESITE", fileDefaults.authCookieSameSite),
				IdleMinutes:      config.GetIntWithDefault("AUTH_COOKIE_IDLE_MINUTES", fileDefaults.authCookieIdleMinutes),
				MaxHours:         config.GetIntWithDefault("AUTH_COOKIE_MAX_HOURS", fileDefaults.authCookieMaxHours),
				TouchIntervalSec: config.GetIntWithDefault("AUTH_SESSION_TOUCH_INTERVAL_SEC", yamlInt(fc.Auth.Cookie.TouchIntervalSec, 60)),
				CSRFEnabled:      parseBoolDefault("AUTH_COOKIE_CSRF_ENABLED", fileDefaults.authCookieCSRFEnabled),
				CSRFExemptPaths:  splitCSVDefault("AUTH_COOKIE_CSRF_EXEMPT", fileDefaults.authCookieCSRFExempt),
			},
			OIDC: AuthOIDCConfig{
				Enabled:               parseBoolDefault("AUTH_OIDC_ENABLED", fileDefaults.authOIDCEnabled),
				IssuerURL:             config.GetStringWithDefault("AUTH_OIDC_ISSUER_URL", fileDefaults.authOIDCIssuerURL),
				ClientID:              config.GetStringWithDefault("AUTH_OIDC_CLIENT_ID", fileDefaults.authOIDCClientID),
				ClientSecret:          config.Get("AUTH_OIDC_CLIENT_SECRET"),
				RedirectURL:           config.GetStringWithDefault("AUTH_OIDC_REDIRECT_URL", fileDefaults.authOIDCRedirectURL),
				PublicOrigins:         splitCSVDefault("AUTH_OIDC_PUBLIC_ORIGINS", fileDefaults.authOIDCPublicOrigins),
				Scopes:                splitCSVDefault("AUTH_OIDC_SCOPES", fileDefaults.authOIDCScopes),
				EmailClaim:            config.GetStringWithDefault("AUTH_OIDC_EMAIL_CLAIM", fileDefaults.authOIDCEmailClaim),
				LinkByEmail:           parseBoolDefault("AUTH_OIDC_LINK_BY_EMAIL", fileDefaults.authOIDCLinkByEmail),
				LoginRedirectURL:      config.GetStringWithDefault("AUTH_OIDC_LOGIN_REDIRECT", firstNonEmpty(fileDefaults.authOIDCLoginRedirect, "/manage/workbench")),
				PostLogoutRedirectURL: config.GetStringWithDefault("AUTH_OIDC_POST_LOGOUT_REDIRECT", fileDefaults.authOIDCPostLogoutRedirect),
			},
		},
		Repository: RepositoryConfig{
			PublishRoot:            config.GetStringWithDefault("REPOSITORY_PUBLISH_ROOT", fileDefaults.repoPublishRoot),
			PublicBaseURL:          config.GetStringWithDefault("REPOSITORY_PUBLIC_BASE_URL", fileDefaults.repoPublicBaseURL),
			SigningKeyFile:         config.GetStringWithDefault("REPOSITORY_SIGNING_KEY_FILE", fileDefaults.repoSigningKeyFile),
			SigningKeyPassphrase:   config.GetStringWithDefault("REPOSITORY_SIGNING_KEY_PASSPHRASE", fileDefaults.repoSigningKeyPassphrase),
			SigningKeyName:         config.GetStringWithDefault("REPOSITORY_SIGNING_KEY_NAME", fileDefaults.repoSigningKeyName),
			MaxPackageBytes:        parseInt64Default("REPOSITORY_MAX_PACKAGE_BYTES", fileDefaults.repoMaxPackageBytes),
			DownloadWorkers:        config.GetIntWithDefault("REPOSITORY_DOWNLOAD_WORKERS", fileDefaults.repoDownloadWorkers),
			RevisionKeep:           config.GetIntWithDefault("REPOSITORY_REVISION_KEEP", fileDefaults.repoRevisionKeep),
			NodeCAFile:             config.GetStringWithDefault("REPOSITORY_NODE_CA_FILE", fileDefaults.repoNodeCAFile),
			NodeClientCertFile:     config.GetStringWithDefault("REPOSITORY_NODE_CLIENT_CERT_FILE", fileDefaults.repoNodeClientCertFile),
			NodeClientKeyFile:      config.GetStringWithDefault("REPOSITORY_NODE_CLIENT_KEY_FILE", fileDefaults.repoNodeClientKeyFile),
			NodeInsecureSkipVerify: parseBoolDefault("REPOSITORY_NODE_INSECURE_SKIP_VERIFY", fileDefaults.repoNodeInsecureSkip),
			LockMode:               config.GetStringWithDefault("REPOSITORY_LOCK_MODE", fileDefaults.repoLockMode),
			LocalWorkers:           config.GetIntWithDefault("REPOSITORY_LOCAL_WORKERS", fileDefaults.repoLocalWorkers),
		},
		Artifact: ArtifactConfig{
			Root:             config.GetStringWithDefault("ARTIFACT_ROOT", fileDefaults.artifactRoot),
			MaxBytes:         parseInt64Default("ARTIFACT_MAX_BYTES", fileDefaults.artifactMaxBytes),
			ChunkBytes:       parseInt64Default("ARTIFACT_CHUNK_BYTES", fileDefaults.artifactChunkBytes),
			RetentionHours:   config.GetIntWithDefault("ARTIFACT_RETENTION_HOURS", yamlInt(fc.Artifact.RetentionHours, 168)),
			UploadGraceHours: config.GetIntWithDefault("ARTIFACT_UPLOAD_GRACE_HOURS", yamlInt(fc.Artifact.UploadGraceHours, 24)),
		},
		Release: ReleaseConfig{
			Dir:              config.GetStringWithDefault("RELEASE_DIR", yamlString(fc.Release.Dir, "./data/releases")),
			MaxArtifactBytes: parseInt64Default("RELEASE_MAX_ARTIFACT_BYTES", yamlInt64NonZero(fc.Release.MaxArtifactBytes, 512<<20)),
			MaxManifestBytes: parseInt64Default("RELEASE_MAX_MANIFEST_BYTES", yamlInt64NonZero(fc.Release.MaxManifestBytes, 1<<20)),
		},
		Blob: BlobConfig{
			Driver: strings.ToLower(strings.TrimSpace(config.GetStringWithDefault("BLOB_DRIVER", fileDefaults.blobDriver))),
			S3: S3Config{
				Endpoint:           strings.TrimRight(config.GetStringWithDefault("BLOB_S3_ENDPOINT", fileDefaults.blobS3Endpoint), "/"),
				Region:             strings.TrimSpace(config.GetStringWithDefault("BLOB_S3_REGION", fileDefaults.blobS3Region)),
				Bucket:             strings.TrimSpace(config.GetStringWithDefault("BLOB_S3_BUCKET", fileDefaults.blobS3Bucket)),
				AccessKey:          strings.TrimSpace(config.GetStringWithDefault("BLOB_S3_ACCESS_KEY", fileDefaults.blobS3AccessKey)),
				SecretKey:          config.GetStringWithDefault("BLOB_S3_SECRET_KEY", fileDefaults.blobS3SecretKey),
				Prefix:             strings.Trim(config.GetStringWithDefault("BLOB_S3_PREFIX", fileDefaults.blobS3Prefix), "/"),
				UsePathStyle:       parseBoolDefault("BLOB_S3_USE_PATH_STYLE", fileDefaults.blobS3UsePathStyle),
				InsecureSkipVerify: parseBoolDefault("BLOB_S3_INSECURE_SKIP_VERIFY", fileDefaults.blobS3InsecureSkipVerify),
			},
		},
		Command: CommandConfig{
			DefaultTimeoutSec: config.GetIntWithDefault("COMMAND_DEFAULT_TIMEOUT_SEC", fileDefaults.commandDefaultTimeoutSec),
			MaxTimeoutSec:     config.GetIntWithDefault("COMMAND_MAX_TIMEOUT_SEC", fileDefaults.commandMaxTimeoutSec),
			MaxOutputBytes:    parseInt64Default("COMMAND_MAX_OUTPUT_BYTES", fileDefaults.commandMaxOutputBytes),
			PendingTTLMinutes: config.GetIntWithDefault("COMMAND_PENDING_TTL_MINUTES", fileDefaults.commandPendingTTLMinutes),
		},
		Metric: MetricConfig{
			RetentionHours:    config.GetIntWithDefault("METRIC_RETENTION_HOURS", fileDefaults.metricRetentionHours),
			RawRetentionHours: config.GetIntWithDefault("METRIC_RAW_RETENTION_HOURS", fileDefaults.metricRawRetentionHours),
			RollupIntervalSec: config.GetIntWithDefault("METRIC_ROLLUP_INTERVAL_SEC", fileDefaults.metricRollupIntervalSec),
		},
		// 远程终端（issue #95/#96）：长轮询缺省关闭；保留期/空闲窗口缺省与
		// 原常量一致（7 天 / 30 分钟），只是把常量做成配置；会话鉴权缺省
		// 收紧为属主口径（TERMINAL_LEGACY_AUTHZ=true 显式回退）。
		Terminal: TerminalConfig{
			LongPollEnabled: parseBoolDefault("TERMINAL_LONG_POLL_ENABLED", fc.Terminal.LongPollEnabled),
			RetentionDays:   config.GetIntWithDefault("TERMINAL_RETENTION_DAYS", yamlIntNonZero(fc.Terminal.RetentionDays, 7)),
			IdleTimeoutMin:  config.GetIntWithDefault("TERMINAL_IDLE_TIMEOUT_MIN", yamlIntNonZero(fc.Terminal.IdleTimeoutMin, 30)),
			LegacyAuthz:     parseBoolDefault("TERMINAL_LEGACY_AUTHZ", fc.Terminal.LegacyAuthz),
		},
		// issue #66：/metrics 抓取令牌，缺省空 = 端点关闭。
		Metrics: MetricsConfig{
			Token: config.GetStringWithDefault("METRICS_TOKEN", fc.Metrics.Token),
		},
		PluginData: PluginDataConfig{
			RetentionHours:  config.GetIntWithDefault("PLUGIN_DATA_RETENTION_HOURS", fileDefaults.pluginDataRetentionHours),
			MaxPayloadBytes: parseInt64Default("PLUGIN_DATA_MAX_BYTES", fileDefaults.pluginDataMaxBytes),
		},
		BPFTelemetry: BPFTelemetryConfig{
			HistoryWindowHours:     config.GetIntWithDefault("BPF_HISTORY_WINDOW_HOURS", yamlIntNonZero(fc.BPFTelemetry.HistoryWindowHours, 24)),
			RetentionHours:         config.GetIntWithDefault("BPF_RETENTION_HOURS", yamlInt(fc.BPFTelemetry.RetentionHours, 720)),
			MaxItemsPerPayload:     config.GetIntWithDefault("BPF_MAX_ITEMS_PER_PAYLOAD", yamlIntNonZero(fc.BPFTelemetry.MaxItemsPerPayload, 1000)),
			RollupEnabled:          rollupEnabled,
			Rollup1mRetentionHours: config.GetIntWithDefault("BPF_ROLLUP_1M_RETENTION_HOURS", yamlInt(fc.BPFTelemetry.Rollup1mRetentionHours, 720)),
			Rollup5mRetentionHours: config.GetIntWithDefault("BPF_ROLLUP_5M_RETENTION_HOURS", yamlInt(fc.BPFTelemetry.Rollup5mRetentionHours, 2160)),
			Rollup1hRetentionHours: config.GetIntWithDefault("BPF_ROLLUP_1H_RETENTION_HOURS", yamlInt(fc.BPFTelemetry.Rollup1hRetentionHours, 4320)),
		},
		Audit: AuditConfig{
			ReadEnabled:   parseBoolDefault("AUDIT_READ_ENABLED", fileDefaults.auditReadEnabled),
			RetentionDays: config.GetIntWithDefault("AUDIT_RETENTION_DAYS", fileDefaults.auditRetentionDays),
		},
		Event: EventConfig{
			DispatchIntervalSec:   config.GetIntWithDefault("EVENT_DISPATCH_INTERVAL_SEC", yamlIntNonZero(fc.Event.DispatchIntervalSec, 5)),
			MaxAttempts:           config.GetIntWithDefault("EVENT_MAX_ATTEMPTS", yamlIntNonZero(fc.Event.MaxAttempts, 8)),
			RetryBaseSec:          config.GetIntWithDefault("EVENT_RETRY_BASE_SEC", yamlIntNonZero(fc.Event.RetryBaseSec, 5)),
			WebhookTimeoutSec:     config.GetIntWithDefault("EVENT_WEBHOOK_TIMEOUT_SEC", yamlIntNonZero(fc.Event.WebhookTimeoutSec, 10)),
			AgentWatchIntervalSec: config.GetIntWithDefault("EVENT_AGENT_WATCH_INTERVAL_SEC", yamlIntNonZero(fc.Event.AgentWatchIntervalSec, 30)),
			TaskWatchIntervalSec:  config.GetIntWithDefault("EVENT_TASK_WATCH_INTERVAL_SEC", yamlIntNonZero(fc.Event.TaskWatchIntervalSec, 15)),
		},
		Idempotency: IdempotencyConfig{
			RetentionHours: config.GetIntWithDefault("IDEMPOTENCY_RETENTION_HOURS", yamlIntNonZero(fc.Idempotency.RetentionHours, 24)),
		},
		Coordination: CoordinationConfig{
			Enabled: parseBoolDefault("COORDINATION_ENABLED", yamlBool(fc.Coordination.Enabled, true)),
		},
		Verify: VerifyConfig{
			WorkerIntervalSec: config.GetIntWithDefault("VERIFY_WORKER_INTERVAL_SEC", yamlIntNonZero(fc.Verify.WorkerIntervalSec, 15)),
			BaselineWindowSec: config.GetIntWithDefault("VERIFY_BASELINE_WINDOW_SEC", yamlIntNonZero(fc.Verify.BaselineWindowSec, 600)),
			VerifyWindowSec:   config.GetIntWithDefault("VERIFY_WINDOW_SEC", yamlIntNonZero(fc.Verify.VerifyWindowSec, 600)),
			VerifyAfterSec:    config.GetIntWithDefault("VERIFY_AFTER_SEC", yamlIntNonZero(fc.Verify.VerifyAfterSec, 300)),
		},
		ShutdownTimeout:  config.ParseDuration(config.Get("SHUTDOWN_TIMEOUT"), 10*time.Second),
		CORSAllowOrigins: splitCSVDefault("CORS_ALLOW_ORIGINS", strings.Join(fc.CORSAllowOrigins, ",")),
		// issue #73：安全头缺省开启、CSP 先 Report-Only 观察。
		Security: SecurityConfig{
			Enabled: parseBoolDefault("SECURITY_HEADERS_ENABLED", yamlBool(fc.Security.Enabled, true)),
			CSPMode: config.GetStringWithDefault("SECURITY_CSP_MODE", yamlString(fc.Security.CSPMode, "report-only")),
			HSTS:    parseBoolDefault("SECURITY_HSTS_ENABLED", fc.Security.HSTS),
		},
		Tracing: TracingConfig{
			Endpoint:   config.GetStringWithDefault("TRACING_ENDPOINT", strings.TrimSpace(fc.Tracing.Endpoint)),
			Protocol:   config.GetStringWithDefault("TRACING_PROTOCOL", yamlString(fc.Tracing.Protocol, "grpc")),
			Insecure:   parseBoolDefault("TRACING_INSECURE", yamlBool(fc.Tracing.Insecure, true)),
			SampleRate: parseFloatDefault("TRACING_SAMPLE_RATE", yamlFloatNonZero(fc.Tracing.SampleRate, 1.0)),
		},
		// OTel 语义导出（issue #39）：缺省关闭（Enabled=false），显式
		// OTEL_EXPORT_ENABLED=true 才生效。
		OTelExport: OTelExportConfig{
			Enabled:     parseBoolDefault("OTEL_EXPORT_ENABLED", fc.OTelExport.Enabled),
			Endpoint:    config.GetStringWithDefault("OTEL_EXPORT_ENDPOINT", yamlString(fc.OTelExport.Endpoint, "http://127.0.0.1:4318")),
			IntervalSec: config.GetIntWithDefault("OTEL_EXPORT_INTERVAL_SEC", yamlIntNonZero(fc.OTelExport.IntervalSec, 30)),
			BatchSize:   config.GetIntWithDefault("OTEL_EXPORT_BATCH_SIZE", yamlIntNonZero(fc.OTelExport.BatchSize, 500)),
			QueueSize:   config.GetIntWithDefault("OTEL_EXPORT_QUEUE_SIZE", yamlIntNonZero(fc.OTelExport.QueueSize, 8)),
			TimeoutSec:  config.GetIntWithDefault("OTEL_EXPORT_TIMEOUT_SEC", yamlIntNonZero(fc.OTelExport.TimeoutSec, 10)),
		},
		AI: AIConfig{
			AttachmentDir:            config.GetStringWithDefault("AI_ATTACHMENT_DIR", yamlString(fc.AI.AttachmentDir, "./data/ai-attachments")),
			MaxAttachmentBytes:       parseInt64Default("AI_MAX_ATTACHMENT_BYTES", yamlInt64NonZero(fc.AI.MaxAttachmentBytes, 20<<20)),
			MaxAttachmentsPerMessage: config.GetIntWithDefault("AI_MAX_ATTACHMENTS", yamlIntNonZero(fc.AI.MaxAttachmentsPerMessage, 5)),
			AttachmentTextBytes:      parseInt64Default("AI_ATTACHMENT_TEXT_BYTES", yamlInt64NonZero(fc.AI.AttachmentTextBytes, 64<<10)),
			AttachmentTTLHours:       config.GetIntWithDefault("AI_ATTACHMENT_TTL_HOURS", yamlIntNonZero(fc.AI.AttachmentTTLHours, 24)),
		},
		AIService: AIServiceConfig{
			BaseURL:    strings.TrimRight(config.GetStringWithDefault("AI_SERVICE_BASE_URL", fileDefaults.aiServiceBaseURL), "/"),
			Token:      config.GetStringWithDefault("AI_SERVICE_TOKEN", fileDefaults.aiServiceToken),
			TimeoutSec: config.GetIntWithDefault("AI_SERVICE_TIMEOUT_SEC", fileDefaults.aiServiceTimeoutSec),
			Model:      config.GetStringWithDefault("AI_SERVICE_MODEL", fileDefaults.aiServiceModel),
		},
		Diagnosis: DiagnosisConfig{
			DefaultDurationSec: config.GetIntWithDefault("DIAGNOSIS_DEFAULT_DURATION_SEC", yamlIntNonZero(fc.Diagnosis.DefaultDurationSec, 60)),
			MaxDurationSec:     config.GetIntWithDefault("DIAGNOSIS_MAX_DURATION_SEC", yamlIntNonZero(fc.Diagnosis.MaxDurationSec, 600)),
			MaxEvidenceBytes:   parseInt64Default("DIAGNOSIS_MAX_EVIDENCE_BYTES", yamlInt64NonZero(fc.Diagnosis.MaxEvidenceBytes, 256<<10)),
			ResultTTLHours:     config.GetIntWithDefault("DIAGNOSIS_RESULT_TTL_HOURS", yamlIntNonZero(fc.Diagnosis.ResultTTLHours, 72)),
			LeaseGraceSec:      config.GetIntWithDefault("DIAGNOSIS_LEASE_GRACE_SEC", yamlIntNonZero(fc.Diagnosis.LeaseGraceSec, 120)),
			PendingTTLMinutes:  config.GetIntWithDefault("DIAGNOSIS_PENDING_TTL_MINUTES", yamlIntNonZero(fc.Diagnosis.PendingTTLMinutes, 60)),
		},
		Alert: AlertConfig{
			EvalIntervalSec:   config.GetIntWithDefault("ALERT_EVAL_INTERVAL_SEC", yamlIntNonZero(fc.Alert.EvalIntervalSec, 60)),
			AutoDiagEnabled:   parseBoolDefault("ALERT_AUTODIAG_ENABLED", fc.Alert.AutoDiagEnabled),
			CooldownSec:       config.GetIntWithDefault("ALERT_COOLDOWN_SEC", yamlIntNonZero(fc.Alert.CooldownSec, 1800)),
			NodeConcurrency:   config.GetIntWithDefault("ALERT_NODE_CONCURRENCY", yamlIntNonZero(fc.Alert.NodeConcurrency, 1)),
			GlobalConcurrency: config.GetIntWithDefault("ALERT_GLOBAL_CONCURRENCY", yamlIntNonZero(fc.Alert.GlobalConcurrency, 10)),
			WebhookURL:        strings.TrimRight(config.GetStringWithDefault("ALERT_WEBHOOK_URL", fc.Alert.WebhookURL), " "),
			WebhookTimeoutSec: config.GetIntWithDefault("ALERT_WEBHOOK_TIMEOUT_SEC", yamlIntNonZero(fc.Alert.WebhookTimeoutSec, 10)),
			RetentionDays:     config.GetIntWithDefault("ALERT_RETENTION_DAYS", yamlInt(fc.Alert.RetentionDays, 180)),
			InboundToken:      strings.TrimSpace(config.GetStringWithDefault("ALERT_INBOUND_TOKEN", fc.Alert.InboundToken)),
			InboundAutoDiag:   parseBoolDefault("ALERT_INBOUND_AUTODIAG", fc.Alert.InboundAutoDiag),
			InboundProjectID:  uint64(config.GetIntWithDefault("ALERT_INBOUND_PROJECT_ID", int(fc.Alert.InboundProjectID))),
			// 行为开关：alert 包按「env 显式设置 > 这里的值」读取（alertSwitch）。
			MetricRuleSustained:      parseBoolDefault("ALERT_METRIC_RULE_SUSTAINED", fc.Alert.MetricRuleSustained),
			AutoResolve:              parseBoolDefault("ALERT_AUTO_RESOLVE", fc.Alert.AutoResolve),
			NotifyAsync:              parseBoolDefault("ALERT_NOTIFY_ASYNC", fc.Alert.NotifyAsync),
			NotifyAggregate:          parseBoolDefault("ALERT_NOTIFY_AGGREGATE", fc.Alert.NotifyAggregate),
			NotifyRetryEnabled:       parseBoolDefault("ALERT_NOTIFY_RETRY", fc.Alert.NotifyRetryEnabled),
			NotifyWorkers:            config.GetIntWithDefault("ALERT_NOTIFY_WORKERS", yamlIntNonZero(fc.Alert.NotifyWorkers, 2)),
			NotifyRateLimitPerMinute: config.GetIntWithDefault("ALERT_NOTIFY_RATE_PER_MIN", fc.Alert.NotifyRateLimitPerMinute),
		},
		Vuln: VulnConfig{
			ScanEnabled:         parseBoolDefault("VULN_SCAN_ENABLED", fileDefaults.vulnScanEnabled),
			ScanIntervalHours:   config.GetIntWithDefault("VULN_SCAN_INTERVAL_HOURS", fileDefaults.vulnScanIntervalHours),
			OSVAPIURL:           strings.TrimRight(config.GetStringWithDefault("VULN_OSV_API_URL", fileDefaults.vulnOSVAPIURL), "/"),
			RequestTimeoutSec:   config.GetIntWithDefault("VULN_REQUEST_TIMEOUT_SEC", fileDefaults.vulnRequestTimeoutSec),
			MaxPackagesPerAgent: config.GetIntWithDefault("VULN_MAX_PACKAGES_PER_AGENT", fileDefaults.vulnMaxPackagesPerAgent),
			QueryBatchSize:      config.GetIntWithDefault("VULN_QUERY_BATCH_SIZE", fileDefaults.vulnQueryBatchSize),
			// 此前 env 键漏接线，开关恒为 false（issue #127 同族）。
			RemediationEnabled: parseBoolDefault("VULN_REMEDIATION_ENABLED", fileDefaults.vulnRemediationEnabled),
			OcsaEnabled:        parseBoolDefault("VULN_OCSA_ENABLED", fileDefaults.vulnOcsaEnabled),
			OcsaAPIURL:         strings.TrimRight(config.GetStringWithDefault("VULN_OCSA_API_URL", fileDefaults.vulnOcsaAPIURL), "/"),
		},
		Baseline: BaselineConfig{
			ScanEnabled:       parseBoolDefault("BASELINE_SCAN_ENABLED", fileDefaults.baselineScanEnabled),
			ScanIntervalHours: config.GetIntWithDefault("BASELINE_SCAN_INTERVAL_HOURS", fileDefaults.baselineScanIntervalHours),
		},
		ClickHouse: ClickHouseConfig{
			URL:      strings.TrimRight(config.GetStringWithDefault("CLICKHOUSE_URL", fileDefaults.clickhouseURL), "/"),
			Database: config.GetStringWithDefault("CLICKHOUSE_DATABASE", fileDefaults.clickhouseDatabase),
			Table:    config.GetStringWithDefault("CLICKHOUSE_TABLE", fileDefaults.clickhouseTable),
			User:     config.GetStringWithDefault("CLICKHOUSE_USER", fileDefaults.clickhouseUser),
			Password: config.GetStringWithDefault("CLICKHOUSE_PASSWORD", fileDefaults.clickhousePassword),
		},
		AgentRelease: AgentReleaseConfig{
			ManifestPath: strings.TrimSpace(config.GetStringWithDefault("AGENT_RELEASE_MANIFEST_PATH", fc.AgentRelease.ManifestPath)),
			ManifestURL:  strings.TrimSpace(config.GetStringWithDefault("AGENT_RELEASE_MANIFEST_URL", fc.AgentRelease.ManifestURL)),
			CacheTTLSec:  config.GetIntWithDefault("AGENT_RELEASE_CACHE_TTL_SEC", yamlIntNonZero(fc.AgentRelease.CacheTTLSec, 60)),
		},
		Nacos: NacosConfig{
			// 配置面开关与 dataId（issue #21）：缺省关闭 = 零行为变化。
			ConfigEnabled:     parseBoolDefault("NACOS_CONFIG_ENABLED", false),
			Addr:              strings.TrimSpace(config.Get("NACOS_CONFIG_ADDR")),
			Namespace:         strings.TrimSpace(config.Get("NACOS_CONFIG_NAMESPACE")),
			Group:             strings.TrimSpace(config.Get("NACOS_CONFIG_GROUP")),
			DataId:            strings.TrimSpace(config.Get("NACOS_CONFIG_DATA_ID")),
			Username:          config.Get("NACOS_CONFIG_USERNAME"),
			Password:          config.Get("NACOS_CONFIG_PASSWORD"),
			Env:               strings.ToLower(strings.TrimSpace(config.Get("NACOS_ENV"))),
			FirstReadAttempts: config.GetIntWithDefault("NACOS_FIRST_READ_ATTEMPTS", 0),
		},
	}

	// Nacos 配置面连接参数（issue #21）：显式 NACOS_CONFIG_* 优先，缺省复用
	// NNS 连接身份（同一 Nacos 服务端 / 命名空间 / 分组——注册面与配置面
	// 共用一套连接口径，运维只配 NNS_* 也能开配置面）。
	if cfg.Nacos.Addr == "" {
		cfg.Nacos.Addr = cfg.NNS.ServerAddr
	}
	if cfg.Nacos.Namespace == "" {
		cfg.Nacos.Namespace = cfg.NNS.Namespace
	}
	if cfg.Nacos.Group == "" {
		cfg.Nacos.Group = cfg.NNS.Group
	}

	if v, ok := config.GetBool("METRIC_PURGE_ROLLED_UP_RAW"); ok {
		cfg.Metric.PurgeRolledUpRaw = &v
	}

	// OnetimeTokenOnly：AGENT_ONETIME_TOKEN_ONLY 显式指定优先；其次 YAML；
	// 都没有时 release 模式默认只接受一次性注册令牌（issue #2 收敛注册边界），
	// debug 保持旧行为（共享令牌 / 开放注册，便于本地调试）。
	if v, ok := config.GetBool("AGENT_ONETIME_TOKEN_ONLY"); ok {
		cfg.Agent.OnetimeTokenOnly = v
	} else if fileDefaults.agentOnetimeTokenOnly != nil {
		cfg.Agent.OnetimeTokenOnly = *fileDefaults.agentOnetimeTokenOnly
	} else {
		cfg.Agent.OnetimeTokenOnly = strings.EqualFold(strings.TrimSpace(cfg.Server.Mode), "release")
	}

	redisAddr := config.Get("REDIS_ADDR")
	var sentinelAddrs []string
	if raw := strings.TrimSpace(config.Get("REDIS_SENTINEL_ADDRS")); raw != "" {
		for _, a := range strings.Split(raw, ",") {
			if a = strings.TrimSpace(a); a != "" {
				sentinelAddrs = append(sentinelAddrs, a)
			}
		}
	}
	redisMaster := strings.TrimSpace(config.Get("REDIS_MASTER_NAME"))
	if enabledRedis || redisAddr != "" || len(sentinelAddrs) > 0 || fileDefaults.redisEnabled {
		host, port := "127.0.0.1", 6379
		if redisAddr != "" {
			host, port = splitHostPort(redisAddr, host, port)
		} else if len(sentinelAddrs) == 0 {
			host = config.GetStringWithDefault("REDIS_HOST", fileDefaults.redisHost)
			port = config.GetIntWithDefault("REDIS_PORT", fileDefaults.redisPort)
		}
		cfg.Redis = &RedisConfig{
			Host:          host,
			Port:          port,
			Password:      config.GetStringWithDefault("REDIS_PASSWORD", fileDefaults.redisPassword),
			DB:            config.GetIntWithDefault("REDIS_DB", redisDB),
			SentinelAddrs: sentinelAddrs,
			MasterName:    redisMaster,
		}
	}

	// 文档别名：DATABASE_PASSWORD / DATABASE_SSL_MODE
	if v := os.Getenv("DATABASE_PASSWORD"); v != "" {
		cfg.Database.Password = v
	}
	if v := os.Getenv("DATABASE_SSL_MODE"); v != "" {
		cfg.Database.SSLMode = v
	} else if v := os.Getenv("SSL_MODE"); v != "" {
		cfg.Database.SSLMode = v
	}
	if cfg.Database.Driver == "" {
		return nil, fmt.Errorf("config: DB_DRIVER 必填")
	}
	switch cfg.Database.Driver {
	case "sqlite", "mysql", "postgres":
	default:
		return nil, fmt.Errorf("config: unsupported DB_DRIVER %q", cfg.Database.Driver)
	}
	if cfg.Database.Driver != "sqlite" {
		limit := DefaultSQLMaxOpenConns
		if v := fc.Database.MaxOpenConns; v != nil {
			limit = *v
		}
		if raw := config.Get("DB_MAX_OPEN_CONNS"); raw != "" {
			n, err := strconv.Atoi(strings.TrimSpace(raw))
			if err != nil {
				return nil, fmt.Errorf("config: DB_MAX_OPEN_CONNS must be a positive integer")
			}
			limit = n
		}
		if limit <= 0 {
			return nil, fmt.Errorf("config: DB_MAX_OPEN_CONNS (database.max_open_conns) must be positive")
		}
		cfg.Database.MaxOpenConns = limit
	}
	if cfg.Database.Driver != "sqlite" && cfg.Database.DBName == "" {
		return nil, fmt.Errorf("config: DB_NAME 必填（非 sqlite）")
	}
	if cfg.App.Name == "" {
		return nil, fmt.Errorf("config: APP_NAME 必填")
	}
	// Nacos 配置面（issue #21）：先按环境推导缺省（env → dataId 平台口径
	// <svc>[-prod].yaml），再做接入面校验（开启必须给 Addr、prod 环境
	// dataId 必须 -prod 后缀 fail-fast）。零值开关时两者皆 no-op。
	cfg.Nacos.applyDefaults(cfg.App.Name, cfg.Server.Mode)
	if err := cfg.Nacos.validate(); err != nil {
		return nil, err
	}
	if err := validateBlob(cfg); err != nil {
		return nil, err
	}
	if err := validateProduction(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// validateBlob 校验文件型数据存储后端：BLOB_DRIVER=s3 时必须给出 endpoint 与
// bucket；未知 driver 直接拒绝（与 DB_DRIVER 同口径，fail-fast）。
func validateBlob(cfg *Config) error {
	switch strings.ToLower(strings.TrimSpace(cfg.Blob.Driver)) {
	case "", "local":
		return nil
	case "s3":
		if strings.TrimSpace(cfg.Blob.S3.Endpoint) == "" {
			return fmt.Errorf("config: BLOB_DRIVER=s3 必须设置 BLOB_S3_ENDPOINT")
		}
		if strings.TrimSpace(cfg.Blob.S3.Bucket) == "" {
			return fmt.Errorf("config: BLOB_DRIVER=s3 必须设置 BLOB_S3_BUCKET")
		}
		return nil
	default:
		return fmt.Errorf("config: unsupported BLOB_DRIVER %q (want local or s3)", cfg.Blob.Driver)
	}
}

// 生产模式（SERVER_MODE=release）拒绝开发默认值，避免“默认口令/开放注册”上线。
func validateProduction(cfg *Config) error {
	if !strings.EqualFold(strings.TrimSpace(cfg.Server.Mode), "release") {
		return nil
	}
	if cfg.Auth.JWTSecret == "" || cfg.Auth.JWTSecret == "dev-only-manage-service-secret" {
		return fmt.Errorf("config: release 模式必须显式设置 AUTH_JWT_SECRET")
	}
	if cfg.Auth.AdminInitialPassword == "" || cfg.Auth.AdminInitialPassword == "admin123" {
		return fmt.Errorf("config: release 模式必须显式设置 ADMIN_INITIAL_PASSWORD（不得使用 admin123）")
	}
	// 注册边界（issue #2）：release 默认只接受一次性注册令牌（AGENT_ONETIME_TOKEN_ONLY），
	// 运维可不再持有长期共享凭据；显式回退到共享令牌注册路径时必须配置它，禁止开放注册。
	if !cfg.Agent.OnetimeTokenOnly && strings.TrimSpace(cfg.Agent.RegisterToken) == "" {
		return fmt.Errorf("config: release 模式必须设置 AGENT_REGISTER_TOKEN 或启用 AGENT_ONETIME_TOKEN_ONLY（仅一次性注册令牌）")
	}
	if strings.TrimSpace(cfg.Agent.HTTPListenAddr) != "" &&
		(strings.TrimSpace(cfg.Agent.TLSCertFile) == "" || strings.TrimSpace(cfg.Agent.TLSKeyFile) == "") {
		return fmt.Errorf("config: release 模式 agent 监听器必须配置 TLS（AGENT_TLS_CERT_FILE / AGENT_TLS_KEY_FILE）")
	}
	return nil
}

// Validate 对配置做完整性校验：Load 末尾与 Nacos 首读合并后的快照同口径。
//
// 涵盖 Load 的启动期结构校验（APP_NAME / DB_DRIVER / DB_NAME / max_open_conns）
// 与生产模式必需项。远程配置也可能把启动必需项改坏——合并不合法时调用方
// 放弃远程结果、回落本地配置。
func Validate(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	if cfg.App.Name == "" {
		return fmt.Errorf("config: APP_NAME 必填")
	}
	if cfg.Database.Driver == "" {
		return fmt.Errorf("config: DB_DRIVER 必填")
	}
	switch cfg.Database.Driver {
	case "sqlite", "mysql", "postgres":
	default:
		return fmt.Errorf("config: unsupported DB_DRIVER %q", cfg.Database.Driver)
	}
	if cfg.Database.Driver != "sqlite" {
		if cfg.Database.MaxOpenConns <= 0 {
			return fmt.Errorf("config: DB_MAX_OPEN_CONNS (database.max_open_conns) must be positive")
		}
		if cfg.Database.DBName == "" {
			return fmt.Errorf("config: DB_NAME 必填（非 sqlite）")
		}
	}
	if err := validateBlob(cfg); err != nil {
		return err
	}
	return validateProduction(cfg)
}

// fileConfig 是 etc/config.yaml（或显式 CONFIG_PATH）的结构（仅作 env 缺省底）。
type fileConfig struct {
	Server struct {
		Host string `yaml:"host"`
		Port int    `yaml:"port"`
		// Mode / ReadTimeout / WriteTimeout（issue #127）：此前不在
		// fileConfig 中，YAML 下发的这三个键被静默忽略。
		Mode         string `yaml:"mode"`
		ReadTimeout  int    `yaml:"read_timeout"`
		WriteTimeout int    `yaml:"write_timeout"`
		// TrustedProxyCIDRs 可信代理网段（manage-service#64，env
		// SERVER_TRUSTED_PROXY_CIDRS 优先）。
		TrustedProxyCIDRs []string `yaml:"trusted_proxy_cidrs"`
	} `yaml:"server"`
	RPC struct {
		Enabled bool   `yaml:"enabled"`
		Host    string `yaml:"host"`
		Port    int    `yaml:"port"`
		Timeout int    `yaml:"timeout"`
	} `yaml:"rpc"`
	NNS struct {
		Enabled         bool     `yaml:"enabled"`
		MockMode        bool     `yaml:"mock_mode"`
		Namespace       string   `yaml:"namespace"`
		Group           string   `yaml:"group"`
		ServerAddr      string   `yaml:"server_addr"`
		DepServices     []string `yaml:"dep_services"`
		StaticInstances map[string][]struct {
			IP   string `yaml:"ip"`
			Port uint64 `yaml:"port"`
		} `yaml:"static_instances"`
	} `yaml:"nns"`
	Database struct {
		Driver       string `yaml:"driver"`
		Host         string `yaml:"host"`
		Port         int    `yaml:"port"`
		User         string `yaml:"user"`
		Password     string `yaml:"password"`
		DBName       string `yaml:"db_name"`
		SSLMode      string `yaml:"ssl_mode"`
		MaxOpenConns *int   `yaml:"max_open_conns"`
	} `yaml:"database"`
	Redis *struct {
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		Password string `yaml:"password"`
		DB       int    `yaml:"db"`
	} `yaml:"redis"`
	Log struct {
		Level string `yaml:"level"`
		// 轮转参数（issue #127）：此前不在 fileConfig 中，YAML 键被静默忽略。
		// Compress 三态指针：缺省 true（与旧硬编码一致），显式 false 才关闭。
		Filename   string `yaml:"filename"`
		MaxSize    int    `yaml:"max_size"`
		MaxBackups int    `yaml:"max_backups"`
		MaxAge     int    `yaml:"max_age"`
		Compress   *bool  `yaml:"compress"`
	} `yaml:"log"`
	App struct {
		Name    string `yaml:"name"`
		Version string `yaml:"version"`
	} `yaml:"app"`
	Agent struct {
		OfflineThresholdSec int    `yaml:"offline_threshold_sec"`
		RegisterToken       string `yaml:"register_token"`
		OnetimeTokenOnly    *bool  `yaml:"onetime_token_only"`
		HTTPListenAddr      string `yaml:"http_listen_addr"`
		TLSCertFile         string `yaml:"tls_cert_file"`
		TLSKeyFile          string `yaml:"tls_key_file"`
		ClientCAFile        string `yaml:"client_ca_file"`
		RequireClientCert   bool   `yaml:"require_client_cert"`
		MTLSCAFile          string `yaml:"mtls_ca_file"`
		MTLSCAKeyFile       string `yaml:"mtls_ca_key_file"`
		MTLSCertTTLHours    int    `yaml:"mtls_cert_ttl_hours"`
		TokenTTLHours       int    `yaml:"token_ttl_hours"`
		// TCPRequireCert / TokenCacheTTLSec / HTTPMaxBodyBytes：缺省即零值，
		// 直接以零值承接（0 = 不强制 / 不缓存 / 沿用全局上限）。
		TCPRequireCert   bool  `yaml:"tcp_require_cert"`
		TokenCacheTTLSec int   `yaml:"token_cache_ttl_sec"`
		HTTPMaxBodyBytes int64 `yaml:"http_max_body_bytes"`
	} `yaml:"agent"`
	Relay struct {
		CertIssuanceEnabled bool `yaml:"cert_issuance_enabled"`
		CertTTLHours        int  `yaml:"cert_ttl_hours"`
		ACLEnabled          bool `yaml:"acl_enabled"`
		AuditEnabled        bool `yaml:"audit_enabled"`
		AuditRetentionDays  int  `yaml:"audit_retention_days"`
		IngressEnabled      bool `yaml:"ingress_enabled"`
	} `yaml:"relay"`
	Auth struct {
		JWTSecret                   string `yaml:"jwt_secret"`
		TokenTTLHours               int    `yaml:"token_ttl_hours"`
		AdminInitialPassword        string `yaml:"admin_initial_password"`
		LoginLockoutThreshold       int    `yaml:"login_lockout_threshold"`
		LoginLockoutWindowMinutes   int    `yaml:"login_lockout_window_minutes"`
		LoginLockoutDurationMinutes int    `yaml:"login_lockout_duration_minutes"`
		Cookie                      struct {
			Enabled     bool   `yaml:"enabled"`
			SecureMode  string `yaml:"secure"`
			SameSite    string `yaml:"same_site"`
			IdleMinutes int    `yaml:"idle_minutes"`
			MaxHours    int    `yaml:"max_hours"`
			// TouchIntervalSec 三态指针：nil = 未配置（硬缺省 60），显式 <=0 =
			// 每请求续期的旧行为。
			TouchIntervalSec *int     `yaml:"touch_interval_sec"`
			CSRFEnabled      *bool    `yaml:"csrf_enabled"`
			CSRFExemptPaths  []string `yaml:"csrf_exempt_paths"`
		} `yaml:"cookie"`
		OIDC struct {
			Enabled               bool     `yaml:"enabled"`
			IssuerURL             string   `yaml:"issuer_url"`
			ClientID              string   `yaml:"client_id"`
			RedirectURL           string   `yaml:"redirect_url"`
			PublicOrigins         []string `yaml:"public_origins"`
			Scopes                []string `yaml:"scopes"`
			EmailClaim            string   `yaml:"email_claim"`
			LinkByEmail           bool     `yaml:"link_by_email"`
			LoginRedirectURL      string   `yaml:"login_redirect"`
			PostLogoutRedirectURL string   `yaml:"post_logout_redirect"`
		} `yaml:"oidc"`
	} `yaml:"auth"`
	Repository struct {
		PublishRoot          string `yaml:"publish_root"`
		PublicBaseURL        string `yaml:"public_base_url"`
		SigningKeyFile       string `yaml:"signing_key_file"`
		SigningKeyPassphrase string `yaml:"signing_key_passphrase"`
		SigningKeyName       string `yaml:"signing_key_name"`
		MaxPackageBytes      int64  `yaml:"max_package_bytes"`
		DownloadWorkers      int    `yaml:"download_workers"`
		// RevisionKeep 三态指针：nil = 未配置（保留硬缺省 10），非 nil 含
		// 显式 0（关闭自动回收）。0 是合法值的键不能靠零值判断「已设置」。
		RevisionKeep           *int   `yaml:"revision_keep"`
		NodeCAFile             string `yaml:"node_ca_file"`
		NodeClientCertFile     string `yaml:"node_client_cert_file"`
		NodeClientKeyFile      string `yaml:"node_client_key_file"`
		NodeInsecureSkipVerify bool   `yaml:"node_insecure_skip_verify"`
		LockMode               string `yaml:"lock_mode"`
		LocalWorkers           int    `yaml:"local_workers"`
	} `yaml:"repository"`
	PluginData struct {
		// RetentionHours 三态指针：nil = 未配置（硬缺省 168），显式 0 = 不
		// 自动清理。
		RetentionHours  *int  `yaml:"retention_hours"`
		MaxPayloadBytes int64 `yaml:"max_payload_bytes"`
	} `yaml:"plugin_data"`
	Metric struct {
		// RetentionHours / RawRetentionHours 三态指针：nil = 未配置（硬
		// 缺省 720 / 48），显式 0 分别表示不自动清理 / 禁用分层。
		RetentionHours    *int `yaml:"retention_hours"`
		RawRetentionHours *int `yaml:"raw_retention_hours"`
		RollupIntervalSec int  `yaml:"rollup_interval_sec"`
	} `yaml:"metric"`
	Audit struct {
		ReadEnabled bool `yaml:"read_enabled"`
		// RetentionDays 三态指针：nil = 未配置（硬缺省 180），显式 0 = 不
		// 自动清理。
		RetentionDays *int `yaml:"retention_days"`
	} `yaml:"audit"`
	Command struct {
		DefaultTimeoutSec int   `yaml:"default_timeout_sec"`
		MaxTimeoutSec     int   `yaml:"max_timeout_sec"`
		MaxOutputBytes    int64 `yaml:"max_output_bytes"`
		PendingTTLMinutes int   `yaml:"pending_ttl_minutes"`
	} `yaml:"command"`
	// 以下段落（issue #127）：随仓分发的配置样例与部署 ConfigMap 已在
	// 使用这些键，但此前不在 fileConfig 中被静默忽略；补齐后 Load 开启
	// WithStrict()，未知键直接拒载。
	Artifact struct {
		Root       string `yaml:"root"`
		MaxBytes   int64  `yaml:"max_bytes"`
		ChunkBytes int64  `yaml:"chunk_bytes"`
		// RetentionHours / UploadGraceHours 三态指针：显式 0 = 不自动清理。
		RetentionHours   *int `yaml:"retention_hours"`
		UploadGraceHours *int `yaml:"upload_grace_hours"`
	} `yaml:"artifact"`
	ClickHouse struct {
		URL      string `yaml:"url"`
		Database string `yaml:"database"`
		Table    string `yaml:"table"`
		User     string `yaml:"user"`
		Password string `yaml:"password"`
	} `yaml:"clickhouse"`
	Vuln struct {
		ScanEnabled         bool   `yaml:"scan_enabled"`
		ScanIntervalHours   int    `yaml:"scan_interval_hours"`
		OSVAPIURL           string `yaml:"osv_api_url"`
		RequestTimeoutSec   int    `yaml:"request_timeout_sec"`
		MaxPackagesPerAgent int    `yaml:"max_packages_per_agent"`
		QueryBatchSize      int    `yaml:"query_batch_size"`
		RemediationEnabled  bool   `yaml:"remediation_enabled"`
		OcsaEnabled         bool   `yaml:"ocsa_enabled"`
		OcsaAPIURL          string `yaml:"ocsa_api_url"`
	} `yaml:"vuln"`
	Baseline struct {
		ScanEnabled       bool `yaml:"scan_enabled"`
		ScanIntervalHours int  `yaml:"scan_interval_hours"`
	} `yaml:"baseline"`
	AIService struct {
		BaseURL    string `yaml:"base_url"`
		Token      string `yaml:"token"`
		TimeoutSec int    `yaml:"timeout_sec"`
		Model      string `yaml:"model"`
	} `yaml:"ai_service"`

	// ---- 以下段落由 Load 直接读「本次 YAML」（不经 fileDefaults 全局）----
	// 键面与 Config 的 yaml 标签逐键一致（TestFileConfigCoversConfigYAMLKeys
	// 守护）。此前这些段落只能走 env：本地 YAML 写了要么被静默忽略，要么被
	// 严格解码拒载。0 是合法值的键用指针区分「未配置」与「显式 0」（#147）；
	// 缺省为 true 的开关用 *bool 才能被显式关闭。
	Alert struct {
		EvalIntervalSec   int    `yaml:"eval_interval_sec"`
		AutoDiagEnabled   bool   `yaml:"autodiag_enabled"`
		CooldownSec       int    `yaml:"cooldown_sec"`
		NodeConcurrency   int    `yaml:"node_concurrency"`
		GlobalConcurrency int    `yaml:"global_concurrency"`
		WebhookURL        string `yaml:"webhook_url"`
		WebhookTimeoutSec int    `yaml:"webhook_timeout_sec"`
		// RetentionDays 0 = 不自动清理。
		RetentionDays    *int   `yaml:"retention_days"`
		InboundToken     string `yaml:"inbound_token"`
		InboundAutoDiag  bool   `yaml:"inbound_autodiag"`
		InboundProjectID uint64 `yaml:"inbound_project_id"`
		// 行为开关（#94 / #97 / #92），缺省皆关。
		MetricRuleSustained      bool `yaml:"metric_rule_sustained"`
		AutoResolve              bool `yaml:"auto_resolve"`
		NotifyAsync              bool `yaml:"notify_async"`
		NotifyAggregate          bool `yaml:"notify_aggregate"`
		NotifyRetryEnabled       bool `yaml:"notify_retry_enabled"`
		NotifyWorkers            int  `yaml:"notify_workers"`
		NotifyRateLimitPerMinute int  `yaml:"notify_rate_limit_per_minute"`
	} `yaml:"alert"`
	Terminal struct {
		LongPollEnabled bool `yaml:"long_poll_enabled"`
		RetentionDays   int  `yaml:"retention_days"`
		IdleTimeoutMin  int  `yaml:"idle_timeout_min"`
		LegacyAuthz     bool `yaml:"legacy_authz"`
	} `yaml:"terminal"`
	Metrics struct {
		Token string `yaml:"token"`
	} `yaml:"metrics"`
	BPFTelemetry struct {
		HistoryWindowHours int `yaml:"history_window_hours"`
		// RetentionHours / Rollup*RetentionHours 0 = 不自动清理；
		// RollupEnabled 缺省 true。
		RetentionHours         *int  `yaml:"retention_hours"`
		MaxItemsPerPayload     int   `yaml:"max_items_per_payload"`
		RollupEnabled          *bool `yaml:"rollup_enabled"`
		Rollup1mRetentionHours *int  `yaml:"rollup_1m_retention_hours"`
		Rollup5mRetentionHours *int  `yaml:"rollup_5m_retention_hours"`
		Rollup1hRetentionHours *int  `yaml:"rollup_1h_retention_hours"`
	} `yaml:"bpf_telemetry"`
	Event struct {
		DispatchIntervalSec   int `yaml:"dispatch_interval_sec"`
		MaxAttempts           int `yaml:"max_attempts"`
		RetryBaseSec          int `yaml:"retry_base_sec"`
		WebhookTimeoutSec     int `yaml:"webhook_timeout_sec"`
		AgentWatchIntervalSec int `yaml:"agent_watch_interval_sec"`
		TaskWatchIntervalSec  int `yaml:"task_watch_interval_sec"`
	} `yaml:"event"`
	Tracing struct {
		Endpoint   string  `yaml:"endpoint"`
		Protocol   string  `yaml:"protocol"`
		Insecure   *bool   `yaml:"insecure"` // 缺省 true
		SampleRate float64 `yaml:"sample_rate"`
	} `yaml:"tracing"`
	Idempotency struct {
		RetentionHours int `yaml:"retention_hours"`
	} `yaml:"idempotency"`
	Coordination struct {
		Enabled *bool `yaml:"enabled"` // 缺省 true
	} `yaml:"coordination"`
	Verify struct {
		WorkerIntervalSec int `yaml:"worker_interval_sec"`
		BaselineWindowSec int `yaml:"baseline_window_sec"`
		VerifyWindowSec   int `yaml:"verify_window_sec"`
		VerifyAfterSec    int `yaml:"verify_after_sec"`
	} `yaml:"verify"`
	Security struct {
		Enabled *bool  `yaml:"enabled"` // 缺省 true
		CSPMode string `yaml:"csp_mode"`
		HSTS    bool   `yaml:"hsts"`
	} `yaml:"security"`
	OTelExport struct {
		Enabled     bool   `yaml:"enabled"`
		Endpoint    string `yaml:"endpoint"`
		IntervalSec int    `yaml:"interval_sec"`
		BatchSize   int    `yaml:"batch_size"`
		QueueSize   int    `yaml:"queue_size"`
		TimeoutSec  int    `yaml:"timeout_sec"`
	} `yaml:"otel_export"`
	AI struct {
		AttachmentDir            string `yaml:"attachment_dir"`
		MaxAttachmentBytes       int64  `yaml:"max_attachment_bytes"`
		MaxAttachmentsPerMessage int    `yaml:"max_attachments_per_message"`
		AttachmentTextBytes      int64  `yaml:"attachment_text_bytes"`
		AttachmentTTLHours       int    `yaml:"attachment_ttl_hours"`
	} `yaml:"ai"`
	Release struct {
		Dir              string `yaml:"dir"`
		MaxArtifactBytes int64  `yaml:"max_artifact_bytes"`
		MaxManifestBytes int64  `yaml:"max_manifest_bytes"`
	} `yaml:"release"`
	Blob struct {
		Driver string `yaml:"driver"`
		S3     struct {
			Endpoint           string `yaml:"endpoint"`
			Region             string `yaml:"region"`
			Bucket             string `yaml:"bucket"`
			AccessKey          string `yaml:"access_key"`
			SecretKey          string `yaml:"secret_key"`
			Prefix             string `yaml:"prefix"`
			UsePathStyle       *bool  `yaml:"use_path_style"`
			InsecureSkipVerify *bool  `yaml:"insecure_skip_verify"`
		} `yaml:"s3"`
	} `yaml:"blob"`
	AgentRelease struct {
		ManifestPath string `yaml:"manifest_path"`
		ManifestURL  string `yaml:"manifest_url"`
		CacheTTLSec  int    `yaml:"cache_ttl_sec"`
	} `yaml:"agent_release"`
	Diagnosis struct {
		DefaultDurationSec int   `yaml:"default_duration_sec"`
		MaxDurationSec     int   `yaml:"max_duration_sec"`
		MaxEvidenceBytes   int64 `yaml:"max_evidence_bytes"`
		ResultTTLHours     int   `yaml:"result_ttl_hours"`
		LeaseGraceSec      int   `yaml:"lease_grace_sec"`
		PendingTTLMinutes  int   `yaml:"pending_ttl_minutes"`
	} `yaml:"diagnosis"`
	CORSAllowOrigins []string `yaml:"cors_allow_origins"`
}

type fileDefaultsType struct {
	serverHost              string
	serverPort              int
	serverTrustedProxyCIDRs []string
	// rpc* 对内 RPC 服务面缺省（env 优先，YAML 仅作兜底）。
	rpcEnabled bool
	rpcHost    string
	rpcPort    int
	rpcTimeout int
	// nns* 服务注册发现缺省。
	nnsEnabled     bool
	nnsMockMode    bool
	nnsNamespace   string
	nnsGroup       string
	nnsServerAddr  string
	nnsDepServices []string
	nnsStatic      map[string][]NNSInstanceConfig
	dbDriver       string
	dbHost         string
	dbPort         int
	dbUser         string
	dbPassword     string
	dbName         string
	logLevel       string
	appName        string
	redisEnabled   bool
	redisHost      string
	redisPort      int
	redisPassword  string
	// agentOfflineThresholdSec 缺省 180 秒。
	agentOfflineThresholdSec int
	agentRegisterToken       string
	// agentOnetimeTokenOnly 三态：nil = 未在 YAML 指定（按 SERVER_MODE 推导默认值）。
	agentOnetimeTokenOnly       *bool
	agentHTTPListenAddr         string
	agentTLSCertFile            string
	agentTLSKeyFile             string
	agentClientCAFile           string
	agentRequireClientCert      bool
	agentMTLSCAFile             string
	agentMTLSCAKeyFile          string
	agentMTLSCertTTLHours       int
	agentTokenTTLHours          int
	relayCertIssuanceEnabled    bool
	relayCertTTLHours           int
	relayACLEnabled             bool
	relayAuditEnabled           bool
	relayAuditRetentionDays     int
	relayIngressEnabled         bool
	authJWTSecret               string
	authTokenTTLHours           int
	authLoginLockoutThreshold   int
	authLoginLockoutWindowMin   int
	authLoginLockoutDurationMin int
	authAdminInitialPassword    string
	// Cookie 会话（issue #3）：enabled 缺省 false（storage 兼容），其余见 init()。
	authCookieEnabled     bool
	authCookieSecureMode  string
	authCookieSameSite    string
	authCookieIdleMinutes int
	authCookieMaxHours    int
	authCookieCSRFEnabled bool
	authCookieCSRFExempt  string
	// OIDC RP 登录（issue #23）：YAML 兜底 + env 覆盖；ClientSecret 仅 env（yaml:"-"）。
	authOIDCEnabled            bool
	authOIDCIssuerURL          string
	authOIDCClientID           string
	authOIDCRedirectURL        string
	authOIDCPublicOrigins      string
	authOIDCScopes             string
	authOIDCEmailClaim         string
	authOIDCLinkByEmail        bool
	authOIDCLoginRedirect      string
	authOIDCPostLogoutRedirect string
	repoPublishRoot            string
	repoPublicBaseURL          string
	repoSigningKeyFile         string
	repoSigningKeyPassphrase   string
	repoSigningKeyName         string
	repoMaxPackageBytes        int64
	repoDownloadWorkers        int
	repoRevisionKeep           int
	repoNodeCAFile             string
	repoNodeClientCertFile     string
	repoNodeClientKeyFile      string
	repoNodeInsecureSkip       bool
	repoLockMode               string
	repoLocalWorkers           int
	pluginDataRetentionHours   int
	metricRetentionHours       int
	metricRawRetentionHours    int
	metricRollupIntervalSec    int
	pluginDataMaxBytes         int64
	auditReadEnabled           bool
	auditRetentionDays         int
	commandDefaultTimeoutSec   int
	commandMaxTimeoutSec       int
	commandMaxOutputBytes      int64
	commandPendingTTLMinutes   int
	// server mode/timeout 与 log 轮转（issue #127）：env 优先，YAML 兜底。
	serverMode         string
	serverReadTimeout  int
	serverWriteTimeout int
	logFilename        string
	logMaxSize         int
	logMaxBackups      int
	logMaxAge          int
	logCompress        bool
	// artifact / clickhouse / vuln / baseline / ai_service（issue #127）：
	// 随仓配置样例与部署 ConfigMap 已在下发这些键，补齐缺省底。
	artifactRoot              string
	artifactMaxBytes          int64
	artifactChunkBytes        int64
	blobDriver                string
	blobS3Endpoint            string
	blobS3Region              string
	blobS3Bucket              string
	blobS3AccessKey           string
	blobS3SecretKey           string
	blobS3Prefix              string
	blobS3UsePathStyle        bool
	blobS3InsecureSkipVerify  bool
	clickhouseURL             string
	clickhouseDatabase        string
	clickhouseTable           string
	clickhouseUser            string
	clickhousePassword        string
	vulnScanEnabled           bool
	vulnScanIntervalHours     int
	vulnOSVAPIURL             string
	vulnRequestTimeoutSec     int
	vulnMaxPackagesPerAgent   int
	vulnQueryBatchSize        int
	vulnRemediationEnabled    bool
	vulnOcsaEnabled           bool
	vulnOcsaAPIURL            string
	baselineScanEnabled       bool
	baselineScanIntervalHours int
	aiServiceBaseURL          string
	aiServiceToken            string
	aiServiceTimeoutSec       int
	aiServiceModel            string
}

var (
	// fileDefaults 本次 Load 的「env 缺省底」：init() 硬默认 + 本次 YAML 叠加。
	fileDefaults fileDefaultsType
	// pristineFileDefaults init() 结束时的硬默认快照。Load 每次从它出发再
	// 叠加 YAML——此前 fileDefaults 是粘性的，上一份 YAML 写过的值会渗透到
	// 下一次加载（多次 Load / `go test -count=N` 时「默认关闭」类断言失真）。
	pristineFileDefaults fileDefaultsType
)

func applyFileDefaults(f *fileConfig) {
	if f.Server.Host != "" {
		fileDefaults.serverHost = f.Server.Host
	}
	if f.Server.Port != 0 {
		fileDefaults.serverPort = f.Server.Port
	} else {
		fileDefaults.serverPort = 8080
	}
	if len(f.Server.TrustedProxyCIDRs) > 0 {
		fileDefaults.serverTrustedProxyCIDRs = f.Server.TrustedProxyCIDRs
	}
	// rpc 段：显式 false 不可区分「未配置」，故用指针语义缺失即不覆盖缺省。
	if f.RPC.Enabled {
		fileDefaults.rpcEnabled = true
	}
	if f.RPC.Host != "" {
		fileDefaults.rpcHost = f.RPC.Host
	}
	if f.RPC.Port != 0 {
		fileDefaults.rpcPort = f.RPC.Port
	}
	if f.RPC.Timeout != 0 {
		fileDefaults.rpcTimeout = f.RPC.Timeout
	}
	// nns 段：同上，enabled/mock_mode 只在显式 true 时置位。
	if f.NNS.Enabled {
		fileDefaults.nnsEnabled = true
	}
	if f.NNS.MockMode {
		fileDefaults.nnsMockMode = true
	}
	if f.NNS.Namespace != "" {
		fileDefaults.nnsNamespace = f.NNS.Namespace
	}
	if f.NNS.Group != "" {
		fileDefaults.nnsGroup = f.NNS.Group
	}
	if f.NNS.ServerAddr != "" {
		fileDefaults.nnsServerAddr = f.NNS.ServerAddr
	}
	if len(f.NNS.DepServices) > 0 {
		fileDefaults.nnsDepServices = f.NNS.DepServices
	}
	if len(f.NNS.StaticInstances) > 0 {
		static := map[string][]NNSInstanceConfig{}
		for name, list := range f.NNS.StaticInstances {
			for _, in := range list {
				if in.IP == "" || in.Port == 0 {
					continue
				}
				static[name] = append(static[name], NNSInstanceConfig{IP: in.IP, Port: in.Port})
			}
		}
		if len(static) > 0 {
			fileDefaults.nnsStatic = static
		}
	}
	if f.Database.Driver != "" {
		fileDefaults.dbDriver = f.Database.Driver
	} else {
		fileDefaults.dbDriver = "sqlite"
	}
	fileDefaults.dbHost = f.Database.Host
	fileDefaults.dbPort = f.Database.Port
	fileDefaults.dbUser = f.Database.User
	fileDefaults.dbPassword = f.Database.Password
	if f.Database.DBName != "" {
		fileDefaults.dbName = f.Database.DBName
	} else {
		fileDefaults.dbName = "./data/app.db"
	}
	if f.Log.Level != "" {
		fileDefaults.logLevel = f.Log.Level
	} else {
		fileDefaults.logLevel = "info"
	}
	if f.App.Name != "" {
		fileDefaults.appName = f.App.Name
	} else {
		fileDefaults.appName = "manage-service"
	}
	if f.Agent.OfflineThresholdSec > 0 {
		fileDefaults.agentOfflineThresholdSec = f.Agent.OfflineThresholdSec
	} else if fileDefaults.agentOfflineThresholdSec <= 0 {
		fileDefaults.agentOfflineThresholdSec = 180
	}
	fileDefaults.agentRegisterToken = f.Agent.RegisterToken
	if f.Agent.OnetimeTokenOnly != nil {
		fileDefaults.agentOnetimeTokenOnly = f.Agent.OnetimeTokenOnly
	}
	fileDefaults.agentHTTPListenAddr = f.Agent.HTTPListenAddr
	fileDefaults.agentTLSCertFile = f.Agent.TLSCertFile
	fileDefaults.agentTLSKeyFile = f.Agent.TLSKeyFile
	fileDefaults.agentClientCAFile = f.Agent.ClientCAFile
	fileDefaults.agentRequireClientCert = f.Agent.RequireClientCert
	fileDefaults.agentMTLSCAFile = f.Agent.MTLSCAFile
	fileDefaults.agentMTLSCAKeyFile = f.Agent.MTLSCAKeyFile
	if f.Agent.MTLSCertTTLHours > 0 {
		fileDefaults.agentMTLSCertTTLHours = f.Agent.MTLSCertTTLHours
	}
	if f.Agent.TokenTTLHours > 0 {
		fileDefaults.agentTokenTTLHours = f.Agent.TokenTTLHours
	}
	if f.Relay.CertIssuanceEnabled {
		fileDefaults.relayCertIssuanceEnabled = true
	}
	if f.Relay.CertTTLHours > 0 {
		fileDefaults.relayCertTTLHours = f.Relay.CertTTLHours
	}
	if f.Relay.ACLEnabled {
		fileDefaults.relayACLEnabled = true
	}
	if f.Relay.AuditEnabled {
		fileDefaults.relayAuditEnabled = true
	}
	if f.Relay.AuditRetentionDays > 0 {
		fileDefaults.relayAuditRetentionDays = f.Relay.AuditRetentionDays
	}
	if f.Relay.IngressEnabled {
		fileDefaults.relayIngressEnabled = true
	}
	fileDefaults.authJWTSecret = f.Auth.JWTSecret
	fileDefaults.authAdminInitialPassword = f.Auth.AdminInitialPassword
	fileDefaults.authLoginLockoutThreshold = 10
	fileDefaults.authLoginLockoutWindowMin = 10
	fileDefaults.authLoginLockoutDurationMin = 1
	// Cookie 会话：YAML 里有值才覆盖（env 仍可覆盖），csrf_enabled 用三态
	// 指针区分「未配置（保持缺省 true）」与「显式关闭」。
	if f.Auth.Cookie.Enabled {
		fileDefaults.authCookieEnabled = true
	}
	if f.Auth.Cookie.SecureMode != "" {
		fileDefaults.authCookieSecureMode = f.Auth.Cookie.SecureMode
	}
	if f.Auth.Cookie.SameSite != "" {
		fileDefaults.authCookieSameSite = f.Auth.Cookie.SameSite
	}
	if f.Auth.Cookie.IdleMinutes > 0 {
		fileDefaults.authCookieIdleMinutes = f.Auth.Cookie.IdleMinutes
	}
	if f.Auth.Cookie.MaxHours > 0 {
		fileDefaults.authCookieMaxHours = f.Auth.Cookie.MaxHours
	}
	if f.Auth.Cookie.CSRFEnabled != nil {
		fileDefaults.authCookieCSRFEnabled = *f.Auth.Cookie.CSRFEnabled
	}
	if len(f.Auth.Cookie.CSRFExemptPaths) > 0 {
		fileDefaults.authCookieCSRFExempt = strings.Join(f.Auth.Cookie.CSRFExemptPaths, ",")
	}
	// OIDC：YAML 里有值才覆盖（env 仍可覆盖）；ClientSecret 不在 YAML（yaml:"-"）。
	if f.Auth.OIDC.Enabled {
		fileDefaults.authOIDCEnabled = true
	}
	if v := strings.TrimSpace(f.Auth.OIDC.IssuerURL); v != "" {
		fileDefaults.authOIDCIssuerURL = v
	}
	if v := strings.TrimSpace(f.Auth.OIDC.ClientID); v != "" {
		fileDefaults.authOIDCClientID = v
	}
	if v := strings.TrimSpace(f.Auth.OIDC.RedirectURL); v != "" {
		fileDefaults.authOIDCRedirectURL = v
	}
	if len(f.Auth.OIDC.PublicOrigins) > 0 {
		fileDefaults.authOIDCPublicOrigins = strings.Join(f.Auth.OIDC.PublicOrigins, ",")
	}
	if len(f.Auth.OIDC.Scopes) > 0 {
		fileDefaults.authOIDCScopes = strings.Join(f.Auth.OIDC.Scopes, ",")
	}
	if v := strings.TrimSpace(f.Auth.OIDC.EmailClaim); v != "" {
		fileDefaults.authOIDCEmailClaim = v
	}
	if f.Auth.OIDC.LinkByEmail {
		fileDefaults.authOIDCLinkByEmail = true
	}
	if v := strings.TrimSpace(f.Auth.OIDC.LoginRedirectURL); v != "" {
		fileDefaults.authOIDCLoginRedirect = v
	}
	if v := strings.TrimSpace(f.Auth.OIDC.PostLogoutRedirectURL); v != "" {
		fileDefaults.authOIDCPostLogoutRedirect = v
	}
	if f.Auth.TokenTTLHours > 0 {
		fileDefaults.authTokenTTLHours = f.Auth.TokenTTLHours
	} else if fileDefaults.authTokenTTLHours <= 0 {
		fileDefaults.authTokenTTLHours = 24
	}
	// 登录防爆破三参数与 token_ttl_hours 相互独立：旧实现把它们嵌在
	// TokenTTLHours > 0 的分支里，YAML 未写 token_ttl_hours 时整组被静默忽略。
	if f.Auth.LoginLockoutThreshold > 0 {
		fileDefaults.authLoginLockoutThreshold = f.Auth.LoginLockoutThreshold
	}
	if f.Auth.LoginLockoutWindowMinutes > 0 {
		fileDefaults.authLoginLockoutWindowMin = f.Auth.LoginLockoutWindowMinutes
	}
	if f.Auth.LoginLockoutDurationMinutes > 0 {
		fileDefaults.authLoginLockoutDurationMin = f.Auth.LoginLockoutDurationMinutes
	}
	if f.Redis != nil {
		fileDefaults.redisEnabled = true
		fileDefaults.redisHost = f.Redis.Host
		fileDefaults.redisPort = f.Redis.Port
		fileDefaults.redisPassword = f.Redis.Password
	}
	if f.Repository.PublishRoot != "" {
		fileDefaults.repoPublishRoot = f.Repository.PublishRoot
	}
	fileDefaults.repoPublicBaseURL = f.Repository.PublicBaseURL
	fileDefaults.repoSigningKeyFile = f.Repository.SigningKeyFile
	fileDefaults.repoSigningKeyPassphrase = f.Repository.SigningKeyPassphrase
	if f.Repository.SigningKeyName != "" {
		fileDefaults.repoSigningKeyName = f.Repository.SigningKeyName
	}
	if f.Repository.MaxPackageBytes > 0 {
		fileDefaults.repoMaxPackageBytes = f.Repository.MaxPackageBytes
	}
	if f.Repository.DownloadWorkers > 0 {
		fileDefaults.repoDownloadWorkers = f.Repository.DownloadWorkers
	}
	if f.Repository.RevisionKeep != nil {
		fileDefaults.repoRevisionKeep = *f.Repository.RevisionKeep
	}
	fileDefaults.repoNodeCAFile = f.Repository.NodeCAFile
	fileDefaults.repoNodeClientCertFile = f.Repository.NodeClientCertFile
	fileDefaults.repoNodeClientKeyFile = f.Repository.NodeClientKeyFile
	fileDefaults.repoNodeInsecureSkip = f.Repository.NodeInsecureSkipVerify
	fileDefaults.repoLockMode = f.Repository.LockMode
	if f.Repository.LocalWorkers > 0 {
		fileDefaults.repoLocalWorkers = f.Repository.LocalWorkers
	}
	// 「0 是合法值」的保留/回收键按三态指针取值：缺失保留硬缺省，显式 0
	// 照常生效。旧实现用 `>= 0` / `!= 0` / `> 0` 判断「已设置」，两个方向
	// 都会出错——不带 metric.raw_retention_hours 的 YAML 会把缺省 48 覆盖
	// 成 0（= 禁用分层），而显式写 0 的「不自动清理」又被当成没写。
	if f.PluginData.RetentionHours != nil {
		fileDefaults.pluginDataRetentionHours = *f.PluginData.RetentionHours
	}
	if f.Metric.RetentionHours != nil {
		fileDefaults.metricRetentionHours = *f.Metric.RetentionHours
	}
	if f.Metric.RawRetentionHours != nil {
		fileDefaults.metricRawRetentionHours = *f.Metric.RawRetentionHours
	}
	if f.Metric.RollupIntervalSec > 0 {
		fileDefaults.metricRollupIntervalSec = f.Metric.RollupIntervalSec
	}
	if f.PluginData.MaxPayloadBytes > 0 {
		fileDefaults.pluginDataMaxBytes = f.PluginData.MaxPayloadBytes
	}
	fileDefaults.auditReadEnabled = f.Audit.ReadEnabled
	if f.Audit.RetentionDays != nil {
		fileDefaults.auditRetentionDays = *f.Audit.RetentionDays
	}
	if f.Command.DefaultTimeoutSec > 0 {
		fileDefaults.commandDefaultTimeoutSec = f.Command.DefaultTimeoutSec
	}
	if f.Command.MaxTimeoutSec > 0 {
		fileDefaults.commandMaxTimeoutSec = f.Command.MaxTimeoutSec
	}
	if f.Command.MaxOutputBytes > 0 {
		fileDefaults.commandMaxOutputBytes = f.Command.MaxOutputBytes
	}
	if f.Command.PendingTTLMinutes > 0 {
		fileDefaults.commandPendingTTLMinutes = f.Command.PendingTTLMinutes
	}
	// server mode / 读写超时与 log 轮转（issue #127）：YAML 里有值才覆盖，
	// env 仍可覆盖。
	if f.Server.Mode != "" {
		fileDefaults.serverMode = f.Server.Mode
	}
	if f.Server.ReadTimeout > 0 {
		fileDefaults.serverReadTimeout = f.Server.ReadTimeout
	}
	if f.Server.WriteTimeout > 0 {
		fileDefaults.serverWriteTimeout = f.Server.WriteTimeout
	}
	if f.Log.Filename != "" {
		fileDefaults.logFilename = f.Log.Filename
	}
	if f.Log.MaxSize > 0 {
		fileDefaults.logMaxSize = f.Log.MaxSize
	}
	if f.Log.MaxBackups > 0 {
		fileDefaults.logMaxBackups = f.Log.MaxBackups
	}
	if f.Log.MaxAge > 0 {
		fileDefaults.logMaxAge = f.Log.MaxAge
	}
	if f.Log.Compress != nil {
		fileDefaults.logCompress = *f.Log.Compress
	}
	// artifact / clickhouse / vuln / baseline / ai_service（issue #127）。
	if f.Artifact.Root != "" {
		fileDefaults.artifactRoot = f.Artifact.Root
	}
	if f.Artifact.MaxBytes > 0 {
		fileDefaults.artifactMaxBytes = f.Artifact.MaxBytes
	}
	if f.Artifact.ChunkBytes > 0 {
		fileDefaults.artifactChunkBytes = f.Artifact.ChunkBytes
	}
	if v := strings.TrimSpace(f.Blob.Driver); v != "" {
		fileDefaults.blobDriver = v
	}
	if v := strings.TrimSpace(f.Blob.S3.Endpoint); v != "" {
		fileDefaults.blobS3Endpoint = v
	}
	if v := strings.TrimSpace(f.Blob.S3.Region); v != "" {
		fileDefaults.blobS3Region = v
	}
	if v := strings.TrimSpace(f.Blob.S3.Bucket); v != "" {
		fileDefaults.blobS3Bucket = v
	}
	if v := strings.TrimSpace(f.Blob.S3.AccessKey); v != "" {
		fileDefaults.blobS3AccessKey = v
	}
	if v := strings.TrimSpace(f.Blob.S3.SecretKey); v != "" {
		fileDefaults.blobS3SecretKey = v
	}
	if v := strings.TrimSpace(f.Blob.S3.Prefix); v != "" {
		fileDefaults.blobS3Prefix = v
	}
	if f.Blob.S3.UsePathStyle != nil {
		fileDefaults.blobS3UsePathStyle = *f.Blob.S3.UsePathStyle
	}
	if f.Blob.S3.InsecureSkipVerify != nil {
		fileDefaults.blobS3InsecureSkipVerify = *f.Blob.S3.InsecureSkipVerify
	}
	if v := strings.TrimSpace(f.ClickHouse.URL); v != "" {
		fileDefaults.clickhouseURL = v
	}
	if f.ClickHouse.Database != "" {
		fileDefaults.clickhouseDatabase = f.ClickHouse.Database
	}
	if f.ClickHouse.Table != "" {
		fileDefaults.clickhouseTable = f.ClickHouse.Table
	}
	if f.ClickHouse.User != "" {
		fileDefaults.clickhouseUser = f.ClickHouse.User
	}
	fileDefaults.clickhousePassword = f.ClickHouse.Password
	if f.Vuln.ScanEnabled {
		fileDefaults.vulnScanEnabled = true
	}
	if f.Vuln.ScanIntervalHours > 0 {
		fileDefaults.vulnScanIntervalHours = f.Vuln.ScanIntervalHours
	}
	if v := strings.TrimSpace(f.Vuln.OSVAPIURL); v != "" {
		fileDefaults.vulnOSVAPIURL = v
	}
	if f.Vuln.RequestTimeoutSec > 0 {
		fileDefaults.vulnRequestTimeoutSec = f.Vuln.RequestTimeoutSec
	}
	if f.Vuln.MaxPackagesPerAgent > 0 {
		fileDefaults.vulnMaxPackagesPerAgent = f.Vuln.MaxPackagesPerAgent
	}
	if f.Vuln.QueryBatchSize > 0 {
		fileDefaults.vulnQueryBatchSize = f.Vuln.QueryBatchSize
	}
	if f.Vuln.RemediationEnabled {
		fileDefaults.vulnRemediationEnabled = true
	}
	if f.Vuln.OcsaEnabled {
		fileDefaults.vulnOcsaEnabled = true
	}
	if v := strings.TrimSpace(f.Vuln.OcsaAPIURL); v != "" {
		fileDefaults.vulnOcsaAPIURL = v
	}
	if f.Baseline.ScanEnabled {
		fileDefaults.baselineScanEnabled = true
	}
	if f.Baseline.ScanIntervalHours > 0 {
		fileDefaults.baselineScanIntervalHours = f.Baseline.ScanIntervalHours
	}
	if v := strings.TrimSpace(f.AIService.BaseURL); v != "" {
		fileDefaults.aiServiceBaseURL = v
	}
	fileDefaults.aiServiceToken = f.AIService.Token
	if f.AIService.TimeoutSec > 0 {
		fileDefaults.aiServiceTimeoutSec = f.AIService.TimeoutSec
	}
	if f.AIService.Model != "" {
		fileDefaults.aiServiceModel = f.AIService.Model
	}
}

func init() {
	// 无 YAML 时的硬默认
	fileDefaults.serverPort = 8080
	fileDefaults.dbDriver = "sqlite"
	fileDefaults.dbName = "./data/app.db"
	fileDefaults.logLevel = "info"
	fileDefaults.appName = "manage-service"
	fileDefaults.redisHost = "127.0.0.1"
	fileDefaults.redisPort = 6379
	fileDefaults.repoPublishRoot = "./data/publish"
	fileDefaults.repoSigningKeyName = "manage-service"
	fileDefaults.repoMaxPackageBytes = 2 << 30
	fileDefaults.repoDownloadWorkers = 4
	fileDefaults.repoLocalWorkers = 2
	fileDefaults.repoRevisionKeep = 10
	fileDefaults.pluginDataRetentionHours = 168
	fileDefaults.metricRetentionHours = 720
	fileDefaults.metricRawRetentionHours = 48
	fileDefaults.metricRollupIntervalSec = 60
	fileDefaults.auditRetentionDays = 180
	fileDefaults.pluginDataMaxBytes = 20 << 20
	fileDefaults.agentMTLSCertTTLHours = 8760
	fileDefaults.commandDefaultTimeoutSec = 120
	fileDefaults.commandMaxTimeoutSec = 900
	fileDefaults.commandMaxOutputBytes = 256 << 10
	fileDefaults.commandPendingTTLMinutes = 60
	// server mode/timeout 与 log 轮转硬默认（issue #127，与旧 Load 内联默认一致）。
	fileDefaults.serverReadTimeout = 120
	fileDefaults.serverWriteTimeout = 300
	fileDefaults.logMaxSize = 100
	fileDefaults.logMaxBackups = 10
	fileDefaults.logMaxAge = 30
	fileDefaults.logCompress = true
	// artifact / clickhouse / vuln / baseline / ai_service 硬默认（同上）。
	fileDefaults.artifactRoot = "./data/artifacts"
	fileDefaults.artifactMaxBytes = 2 << 30
	fileDefaults.artifactChunkBytes = 8 << 20
	// blob 存储后端：缺省 local（本地目录），S3 兼容端点缺省 path-style。
	fileDefaults.blobDriver = "local"
	fileDefaults.blobS3Region = "us-east-1"
	fileDefaults.blobS3UsePathStyle = true
	fileDefaults.clickhouseDatabase = "msg_etl"
	fileDefaults.clickhouseTable = "manage_metrics"
	fileDefaults.clickhouseUser = "default"
	fileDefaults.vulnRequestTimeoutSec = 30
	fileDefaults.vulnMaxPackagesPerAgent = 2000
	fileDefaults.vulnQueryBatchSize = 500
	fileDefaults.aiServiceTimeoutSec = 300
	// Cookie 会话缺省（issue #3 / manage-frontend#3）：功能默认关闭，参数对齐
	// 前端 docs/auth-cookie-migration.md 的建议值（30 分钟滑动 + 12 小时绝对）。
	fileDefaults.authCookieSecureMode = "auto"
	fileDefaults.authCookieSameSite = "lax"
	fileDefaults.authCookieIdleMinutes = 30
	fileDefaults.authCookieMaxHours = 12
	fileDefaults.authCookieCSRFEnabled = true
	fileDefaults.authCookieCSRFExempt = "/api/v1/auth/login"
	// OIDC 缺省：总开关关闭、scope/email claim/默认落地与历史默认对齐。
	fileDefaults.authOIDCScopes = "openid,profile,email"
	fileDefaults.authOIDCEmailClaim = "email"
	fileDefaults.authOIDCLoginRedirect = "/manage/workbench"
	// 硬默认到此为止；快照供后续每次 Load 复位（见 pristineFileDefaults）。
	pristineFileDefaults = fileDefaults
}

func splitHostPort(addr, defHost string, defPort int) (string, int) {
	host, port := defHost, defPort
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			host = addr[:i]
			fmt.Sscanf(addr[i+1:], "%d", &port)
			break
		}
	}
	return host, port
}

// firstNonEmpty 取第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// splitCIDRs 解析逗号分隔的 CIDR 列表（manage-service#64）；空段与非法
// 项跳过（非法项留给启动校验/日志，不静默吞掉合法前缀）。
func splitCIDRs(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// firstNonZero 取第一个非零整数。
func firstNonZero(values ...int) int {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

// getBoolWithDefault 读取布尔配置（缺省走默认值）。
//
// oekit/core/config 只提供两值返回的 GetBool（key 不存在时 ok=false），
// 本仓多处需要「缺省值」语义，故在 conf 层收口一处。
func getBoolWithDefault(key string, def bool) bool {
	if v, ok := config.GetBool(key); ok {
		return v
	}
	return def
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			part := s[start:i]
			if part != "" {
				out = append(out, part)
			}
			start = i + 1
		}
	}
	return out
}

// splitCSVDefault 解析 env 中的 CSV；未配置/为空时回退默认值（同样按 CSV 展开）。
func splitCSVDefault(key, def string) []string {
	if s := strings.TrimSpace(config.Get(key)); s != "" {
		return splitCSV(s)
	}
	return splitCSV(def)
}

func parseBoolDefault(key string, def bool) bool {
	if v, ok := config.GetBool(key); ok {
		return v
	}
	return def
}

func parseFloatDefault(key string, def float64) float64 {
	s := config.Get(key)
	if s == "" {
		return def
	}
	var f float64
	if _, err := fmt.Sscanf(s, "%f", &f); err != nil {
		return def
	}
	return f
}

// parseInt64Default 解析 int64；未配置或非法时回退默认值。
func parseInt64Default(key string, def int64) int64 {
	s := strings.TrimSpace(config.Get(key))
	if s == "" {
		return def
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return def
	}
	return v
}

// ---- YAML 缺省取值辅助（fileConfig 尾部后补段落用，#127 / #147）----
//
// Load 的取值次序恒为 env > 本次 YAML > 硬缺省。下面这些函数只负责
// 「本次 YAML → 硬缺省」这一步，其返回值再作为 oekit GetXxxWithDefault 的
// 缺省参数，所以 env 仍然优先。

// yamlInt 三态整数：YAML 写了就采用（含显式 0），否则取硬缺省。只用于 0 有
// 独立语义的键（不自动清理 / 关闭回收 / 禁用分层 / 每请求续期）。
func yamlInt(v *int, def int) int {
	if v != nil {
		return *v
	}
	return def
}

// yamlIntNonZero 非零整数：仅用于 0 没有独立语义的键（0 与缺失等价）。
func yamlIntNonZero(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// yamlInt64NonZero 同 yamlIntNonZero（int64，字节上限类）。
func yamlInt64NonZero(v, def int64) int64 {
	if v > 0 {
		return v
	}
	return def
}

// yamlString 非空字符串才覆盖。
func yamlString(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

// yamlBool 三态布尔：缺省为 true 的开关必须能被 YAML 显式写成 false。
func yamlBool(v *bool, def bool) bool {
	if v != nil {
		return *v
	}
	return def
}

// yamlFloatNonZero 非零浮点（0 与缺失等价）。
func yamlFloatNonZero(v, def float64) float64 {
	if v != 0 {
		return v
	}
	return def
}
