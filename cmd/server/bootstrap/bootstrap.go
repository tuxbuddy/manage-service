// Package bootstrap 组装 oekit 生命周期、日志、指标、数据层与 Hertz 服务。
//
// 对齐生产形态（VersionReleaseManagementService / argus-service）：
//   - bootstrap.New + Run：初始化 → 运行 → 优雅关停
//   - oekit/hertz.RunServer + WithOnReady：探活可建连后置 Ready
//   - mw.DefaultMiddleware：TraceID / Recovery / AccessLog（响应自管）
//   - AddResourceTimeout：单资源独立关停预算
package bootstrap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	hertzapp "github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	hertzconfig "github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/hertz-contrib/cors"
	oekibootstrap "github.com/oekit/bootstrap"
	oekithz "github.com/oekit/hertz"
	"github.com/oekit/hertz/health"
	"github.com/oekit/hertz/hertzotel"
	hzmetrics "github.com/oekit/hertz/metrics"
	"github.com/oekit/logx"
	ekitmetrics "github.com/oekit/metrics"
	mw "github.com/oekit/middleware"
	"github.com/oekit/tracing"

	async "github.com/oekit/concurrency/async"
	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	agenthandler "github.com/tuxbuddy/manage-service/gen/http/handler/agent"
	commandhandler "github.com/tuxbuddy/manage-service/gen/http/handler/command"
	repohandler "github.com/tuxbuddy/manage-service/gen/http/handler/repository"
	hertzrouter "github.com/tuxbuddy/manage-service/gen/http/router"
	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	aiapp "github.com/tuxbuddy/manage-service/internal/app/ai"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	commandapp "github.com/tuxbuddy/manage-service/internal/app/command"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	opsapp "github.com/tuxbuddy/manage-service/internal/app/ops"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	apprepo "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	mirrorhttp "github.com/tuxbuddy/manage-service/internal/transport/http/mirror"
	parityhttp "github.com/tuxbuddy/manage-service/internal/transport/http/parity"
	"github.com/tuxbuddy/manage-service/internal/transport/legacymetrics"

	legacytrpc "github.com/tuxbuddy/manage-service/internal/transport/legacytrpc"
	"github.com/tuxbuddy/manage-service/internal/transport/legacytrpc/trpcwire"
	tcpgw "github.com/tuxbuddy/manage-service/internal/transport/tcp"
)

// Run 启动服务；失败时打印错误并返回非 nil（main 据此 exit 1）。
func Run() error {
	cfg, err := conf.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config failed: %v\n", err)
		return err
	}
	conf.GlobalConfig = cfg

	logger := logx.NewSlogLogger(cfg.App.Name)
	logx.SetDefault(logger)
	// hlog 桥接：Hertz 内建日志汇入 logx
	hlog.SetSilentMode(true)
	hlog.SetLogger(oekithz.NewLogger(logger))

	// 指标统一抓取面：app_build_info / go_* / process_* + 业务计数器
	ekitmetrics.Init(cfg.App.Name)

	// 分布式追踪：必须在一切插桩件构造之前 Init（tracing #170）。
	// TRACING_ENDPOINT 空 = 只装本地 provider 不联网；指标走 /metrics 不走 OTLP。
	traceProv, err := tracing.Init(tracing.Config{
		ServiceName:    cfg.App.Name,
		Endpoint:       cfg.Tracing.Endpoint,
		Protocol:       cfg.Tracing.Protocol,
		Insecure:       cfg.Tracing.Insecure,
		SampleRate:     cfg.Tracing.SampleRate,
		DisableMetrics: true,
	})
	if err != nil {
		logger.Error("tracing init failed", logx.ErrKey, err)
		return err
	}

	b, err := oekibootstrap.New(
		oekibootstrap.WithServiceName(cfg.App.Name),
		oekibootstrap.WithShutdownTimeout(cfg.ShutdownTimeout),
	)
	if err != nil {
		logger.Error("bootstrap new failed", logx.ErrKey, err)
		return err
	}

	return b.Run(func(app *oekibootstrap.App) error {
		app.AddResourceTimeout("tracing", 5*time.Second, func(ctx context.Context) error {
			return traceProv.Shutdown(ctx)
		})

		// --- 数据层（db/redis/种子数据 + 生命周期资源登记）---
		sqlDB, svc, err := initDataLayer(app, cfg, logger)
		if err != nil {
			return err
		}
		// parity handler 的领域服务装载（进程内一次；此前每请求 NewService 实例分裂）
		parityhttp.InitServices()
		authSvc, agentSvc, commandSvc, auditSvc := svc.auth, svc.agent, svc.command, svc.audit

		if cfg.Redis != nil {
			if err := redis.Init(cfg.Redis); err != nil {
				logger.Error("init redis failed", logx.ErrKey, err)
				return err
			}
			rdb := redis.GetClient()
			app.AddResourceTimeout("redis", 5*time.Second, func(ctx context.Context) error {
				return rdb.Close(ctx)
			})
		}

		// --- HTTP ---
		addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
		htrace := hertzotel.NewServerTracing()
		h := server.New(append(hertzTransportOptions(cfg),
			server.WithHostPorts(addr),
			server.WithExitWaitTime(cfg.ShutdownTimeout),
			htrace.Option,
		)...)

		// 标准栈：TraceID → Recovery → AccessLog（DisableResponseWrap：resp 信封自管）
		skip := []string{"/healthz", "/health", "/ping", "/buildVersion", "/metrics", "/ready", "/live"}
		h.Use(htrace.Middleware)
		h.Use(mw.DefaultMiddleware(mw.StackConfig{
			SkipPaths:           skip,
			DisableResponseWrap: true,
		})...)
		h.Use(mw.NewPrometheusMetrics(mw.PrometheusConfig{
			Namespace:   "app_http",
			ServiceName: cfg.App.Name,
			SkipPaths:   []string{"/metrics"},
			Registry:    ekitmetrics.Registry,
		}).Middleware())

		// CORS：oekit middleware 官方边界 = hertz-contrib
		allowOrigins := cfg.CORSAllowOrigins
		if len(allowOrigins) == 0 {
			allowOrigins = []string{"*"}
		}
		h.Use(cors.New(cors.Config{
			AllowOrigins: allowOrigins,
			AllowMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"},
			// X-CSRF-Token：cookie 模式（issue #3）跨域访问时预检需放行双提交头；
			// 同源（BFF）部署不经过 CORS，该放行无副作用。
			AllowHeaders:     []string{"Origin", "Content-Type", "Authorization", "X-Requested-With", "X-CSRF-Token"},
			ExposeHeaders:    []string{"Content-Length", "Content-Type"},
			AllowCredentials: false,
			MaxAge:           24 * time.Hour,
		}))

		// 认证：登录 / 健康检查 / agent 接入端点之外的请求都要求 Bearer token
		// 或 Cookie 会话（AUTH_COOKIE_ENABLED，见 RequireAuth）。
		// agent 接入端点由 agent 协议鉴权（注册令牌 / 后续 mTLS）。
		h.Use(authmw.RequireAuth(authSvc, func(c *hertzapp.RequestContext) bool {
			path := string(c.Path())
			switch path {
			case "/ping", "/health", "/buildVersion", "/ready", "/live", "/version", "/metrics", "/api/v1/auth/login",
				// 登出幂等且无危险副作用：未登录调用也返回成功并尽力清 Cookie。
				"/api/v1/auth/logout",
				"/api/v1/agent-ca/crl", "/api/v1/agent-ca/cert":
				return true
			}
			// 已发布仓库的只读文件面：节点按 URL 直接拉取（不经过控制台鉴权）
			if strings.HasPrefix(path, "/repo/") {
				return true
			}
			// agent 自助升级的清单与制品直链：公开只读 —— 清单条目自带 ed25519 签名，
			// 制品由 agent 侧 sha256 必填校验兜底，信任锚不在传输路径（仅放行 GET，
			// 发布面 POST 仍走控制台 JWT）。
			if strings.HasPrefix(path, "/api/v1/agent-releases/") && string(c.Method()) == "GET" {
				return true
			}
			// 远程 repository-node worker：由节点 token 在 handler 内校验。
			if strings.HasPrefix(path, "/api/v1/repository-node/") {
				return true
			}
			// 旧 tRPC 契约：兼容层自行校验 X-Token/Authorization。
			if strings.HasPrefix(path, "/trpc.") {
				return true
			}
			return authmw.IsAgentEndpoint(string(c.Method()), path)
		}))

		// agent 接入端点鉴权：注册用一次性令牌（release 缺省）或共享令牌（显式回退，
		// 按来源 IP 限流）；心跳等接入端点仍接受存量共享令牌。
		if cfg.Agent.OnetimeTokenOnly {
			if cfg.Agent.RegisterToken != "" {
				logger.Warn("AGENT_ONETIME_TOKEN_ONLY is enabled; AGENT_REGISTER_TOKEN no longer grants " +
					"registration and only authenticates existing agent endpoints (heartbeat etc.)")
			} else {
				logger.Info("agent registration accepts one-time register tokens only (AGENT_ONETIME_TOKEN_ONLY)")
			}
		} else {
			logger.Warn("AGENT_ONETIME_TOKEN_ONLY is disabled; the shared AGENT_REGISTER_TOKEN grants " +
				"unlimited registrations (rate limited per source IP) - migrate to one-time register tokens")
		}
		if cfg.Agent.RegisterToken == "" && !cfg.Agent.OnetimeTokenOnly {
			logger.Warn("AGENT_REGISTER_TOKEN is not set; agent registration/heartbeat endpoints are unauthenticated")
		}
		h.Use(authmw.RequireAgentAuth(agentSvc, cfg.Agent.RegisterToken, cfg.Agent.OnetimeTokenOnly))
		auditSvc = auditsvc.NewService()
		// 审计中间件同时拿到 auth 服务：/trpc.* 兼容路径绕过 RequireAuth，
		// 需要在这里按同一规则解析用户后写审计（issue #5 验收第 3 条）。
		h.Use(authmw.Audit(auditSvc, authSvc))

		// IDL 生成路由
		hertzrouter.GeneratedRegister(h)
		// 控制台会话补充面（issue #3 / manage-frontend#3）：POST /api/v1/auth/logout
		// 吊销服务端会话并下发过期 Cookie（登录/会话恢复走 IDL 的 login/me）。
		parityhttp.RegisterAuthSession(h)
		// 原生化补充路由（实例/集群/清单、运维任务、物料、指标、审计等）
		parityhttp.RegisterInstance(h)
		parityhttp.RegisterOps(h)
		parityhttp.RegisterArtifact(h)
		parityhttp.RegisterMetric(h)
		parityhttp.RegisterAudit(h)
		parityhttp.RegisterRepositoryExtras(h)
		parityhttp.RegisterAgentCA(h)
		parityhttp.RegisterAI(h)
		parityhttp.RegisterFavorite(h)
		parityhttp.RegisterOrg(h)
		parityhttp.RegisterConnection(h)
		parityhttp.RegisterPluginData(h)
		parityhttp.RegisterRepositoryNode(h)
		parityhttp.RegisterConfig(h)
		parityhttp.RegisterAgentRelease(h)
		parityhttp.RegisterCommandExtras(h)
		// bpf 遥测查询面（issue #8）：直方图分位数/桶分布与内核事件列表。
		parityhttp.RegisterBPFTelemetry(h)
		// 统一任务查询/对账面（issue #3）：命令/运维/仓库三类任务同接口
		// 列出、检索与显式对账。
		parityhttp.RegisterTasks(h)
		// 远程内核诊断任务面（issue #9）：白名单模板/创建/取消/对账 +
		// 业务工具目录（ai-service 可发现）。
		parityhttp.RegisterDiagnosis(h)
		// 统一资源解析面（issue #6）：稳定 resource_id → 资源对象。
		parityhttp.RegisterResources(h)
		// 内核异常告警面（issue #10）：规则 CRUD + 告警实例列表/确认/关闭。
		parityhttp.RegisterAlerts(h)
		legacytrpc.Register(h)

		// 公开仓库文件服务：节点按 /repo/<id>/current 或 /repo/<id>/revisions/<rev> 拉取
		mirrorhttp.NewHandler(apprepo.NewStore(cfg.Repository.PublishRoot,
			cfg.Repository.MaxPackageBytes)).Register(h)
		if strings.TrimSpace(cfg.Repository.SigningKeyFile) == "" {
			logger.Warn("REPOSITORY_SIGNING_KEY_FILE is not set; published repository metadata will be unsigned")
		}

		// K8s / 运维探针 + 版本端点
		health.RegisterHealthRoutes(h,
			health.WithCheckers(health.NamedDBChecker("database", sqlDB)),
		)

		// Prometheus 抓取面
		h.GET("/metrics", hzmetrics.MetricsHandler())

		startBackgroundWorkers(app, cfg, logger, auditSvc, commandSvc)

		// 就绪门：TCP 可建连后置 Ready（接入 NNS / K8s readiness 时生效）
		oekithz.RunServer(app, "hertz", h, oekithz.WithOnReady(func(ctx context.Context) {
			app.Ready()
			logger.Info("server ready", "addr", addr)
		}))

		// agent 专用监听器：可选 TLS / mTLS，只暴露 agent 接入端点。
		if strings.TrimSpace(cfg.Agent.HTTPListenAddr) != "" {
			agentServer, err := newAgentServer(cfg, agentSvc, sqlDB)
			if err != nil {
				logger.Error("init agent server failed", logx.ErrKey, err)
				return err
			}
			oekithz.RunServer(app, "hertz-agent", agentServer, oekithz.WithOnReady(func(ctx context.Context) {
				logger.Info("agent server ready", "addr", cfg.Agent.HTTPListenAddr,
					"mtls", cfg.Agent.RequireClientCert)
			}))
		} else if cfg.Agent.TLSCertFile != "" || cfg.Agent.ClientCAFile != "" {
			logger.Warn("agent TLS/mTLS files are configured but AGENT_HTTP_LISTEN_ADDR is empty; ignored")
		}

		if err := startCompatListeners(app, cfg, logger, agentSvc); err != nil {
			return err
		}

		logger.Info("server starting", "addr", addr)
		<-app.Context().Done()
		logger.Info("server stopped")
		return nil
	})
}

// svcDeps 数据层就绪后构造的领域服务集合（HTTP 中间件与后台 worker 共用）。
type svcDeps struct {
	auth    *authsvc.Service
	agent   *agentapp.Service
	command *commandapp.Service
	audit   *auditsvc.Service
}

// initDataLayer 打开数据库、迁移、种子数据（内置命令/初始管理员），
// 并把 db 生命周期登记进 bootstrap。返回裸 sql.DB 供健康检查与 agent 监听复用。
func initDataLayer(app *oekibootstrap.App, cfg *conf.Config, logger logx.Logger,
) (*sql.DB, svcDeps, error) {
	if err := db.Init(&cfg.Database); err != nil {
		logger.Error("init database failed", logx.ErrKey, err)
		return nil, svcDeps{}, err
	}
	if err := db.AutoMigrate(); err != nil {
		logger.Error("auto migrate failed", logx.ErrKey, err)
		return nil, svcDeps{}, err
	}
	// 认证服务依赖全局 DB，必须在 db.Init 之后构造
	authSvc := authsvc.Default()
	agentSvc := agentapp.NewService()
	commandSvc := commandapp.NewService()
	if created, err := commandSvc.SeedBuiltins(context.Background()); err != nil {
		logger.Error("seed builtin commands failed", logx.ErrKey, err)
		return nil, svcDeps{}, err
	} else if created > 0 {
		logger.Info("builtin commands seeded", "count", created)
	}
	if authSvc.UsingDevSecret() {
		logger.Warn("AUTH_JWT_SECRET is not set; using the development JWT secret")
	}
	if created, err := authSvc.EnsureAdmin(context.Background()); err != nil {
		logger.Error("ensure initial admin failed", logx.ErrKey, err)
		return nil, svcDeps{}, err
	} else if created {
		logger.Info("initial admin user created", "username", "admin")
	}
	sqlDB, err := db.GetDB().DB()
	if err != nil {
		logger.Error("get sql.DB failed", logx.ErrKey, err)
		return nil, svcDeps{}, err
	}
	app.AddResourceTimeout("database", 5*time.Second, func(ctx context.Context) error {
		return sqlDB.Close()
	})
	return sqlDB, svcDeps{auth: authSvc, agent: agentSvc, command: commandSvc}, nil
}

// startBackgroundWorkers 拉起全部随进程生命周期运行的后台任务
// （保留期清扫 / 租约收割 / 定时同步调度器）。
func startBackgroundWorkers(app *oekibootstrap.App, cfg *conf.Config, logger logx.Logger,
	auditSvc *auditsvc.Service, commandSvc *commandapp.Service,
) {
	async.GoSafeLabeled("ai-attachment-sweeper", func() { aiapp.Default().RunAttachmentSweeper(app.Context()) })
	async.GoSafeLabeled("plugindata-retention", func() { plugindata.NewService().RunRetention(app.Context(), logger) })
	async.GoSafeLabeled("metric-retention", func() { metricsvc.NewService().RunRetention(app.Context(), cfg.Metric.RetentionHours, logger) })
	// bpf 遥测保留期（issue #8）：直方图/内核事件过期行清理。
	async.GoSafeLabeled("bpf-telemetry-retention", func() { bpftelemetry.NewService().RunRetention(app.Context(), logger) })
	async.GoSafeLabeled("audit-retention", func() { auditSvc.RunRetention(app.Context(), cfg.Audit.RetentionDays, logger) })
	async.GoSafeLabeled("command-reaper", func() { commandSvc.RunReaper(app.Context()) })
	async.GoSafeLabeled("ops-reaper", func() { opsapp.NewService().RunReaper(app.Context()) })
	// 诊断任务收割（issue #9）：租约超时落 unknown 并在下次 Pull 派发卸载
	// 指令；未领取超时直接失败（探针从未挂载，无副作用）。
	async.GoSafeLabeled("diagnosis-reaper", func() {
		parityhttp.DiagnosisReaper(app.Context())
	})
	// 告警评估引擎（issue #10）：周期评估规则（去重/冷却防风暴）、L1→L2
	// 联动任务的完成回写与终态告警保留期清理。
	async.GoSafeLabeled("alert-evaluator", func() { alertapp.NewService().RunEvaluator(app.Context(), logger) })
	async.GoSafeLabeled("node-task-reaper", func() { apprepo.Default().RunNodeTaskReaper(app.Context(), logger) })
	// 仓库控制面租约清理（持有者崩溃后的过期残留行）。
	async.GoSafeLabeled("repo-lease-reaper", func() { apprepo.Default().RunLeaseReaper(app.Context(), logger) })
	// 仓库定时同步调度器（随进程生命周期退出）。
	async.GoSafeLabeled("repo-scheduler", func() { apprepo.Default().RunScheduler(app.Context(), logger) })
}

// startCompatListeners 拉起存量协议兼容监听器：旧 TCP 帧（旧版 agent）与
// 旧 tRPC 二进制帧（LEGACY_TRPC_LISTEN_ADDR 环境变量门控）。
func startCompatListeners(app *oekibootstrap.App, cfg *conf.Config, logger logx.Logger,
	agentSvc *agentapp.Service,
) error {
	// 旧 TCP 帧协议兼容监听器（存量旧版 agent）。
	if strings.TrimSpace(cfg.Agent.TCPListenAddr) != "" {
		async.GoSafe(func() {
			if err := tcpgw.Run(app.Context(), cfg, agentSvc, logger); err != nil {
				logger.Error("legacy TCP gateway stopped", logx.ErrKey, err)
			}
		})
	}

	// 旧 tRPC 二进制帧兼容监听器（unary，protobuf/json）。
	if address := strings.TrimSpace(os.Getenv("LEGACY_TRPC_LISTEN_ADDR")); address != "" {
		gateway, gatewayErr := trpcwire.New(trpcwire.Config{
			BaseURL:           fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port),
			DefaultToken:      strings.TrimSpace(os.Getenv("LEGACY_TRPC_DEFAULT_TOKEN")),
			TLSCertFile:       strings.TrimSpace(os.Getenv("LEGACY_TRPC_TLS_CERT_FILE")),
			TLSKeyFile:        strings.TrimSpace(os.Getenv("LEGACY_TRPC_TLS_KEY_FILE")),
			ClientCAFile:      strings.TrimSpace(os.Getenv("LEGACY_TRPC_CLIENT_CA_FILE")),
			RequireClientCert: strings.EqualFold(strings.TrimSpace(os.Getenv("LEGACY_TRPC_REQUIRE_CLIENT_CERT")), "true"),
		})
		if gatewayErr != nil {
			logger.Error("init legacy tRPC gateway failed", logx.ErrKey, gatewayErr)
			return gatewayErr
		}
		async.GoSafe(func() {
			if err := gateway.Run(app.Context(), address); err != nil {
				logger.Error("legacy tRPC gateway stopped", logx.ErrKey, err)
			}
		})
		logger.Info("legacy tRPC gateway started", "addr", address, "services", gateway.ServiceCount())
	}
	return nil
}

// hertzTransportOptions 是主服务与 agent 监听共用的传输层限制。
// 此前 ReadTimeout/WriteTimeout 配置从未生效（Hertz 默认读窗口 3 分钟、
// 请求体上限 4MiB）——4MiB 会把物料分片上传（默认 8MiB）、插件数据
// （上限 20MiB）和物料 multipart（上限 2GiB）全部 413 掉。
// 写超时按 0=不限制处理，避免掐断大文件下载与 AI SSE 流。
func hertzTransportOptions(cfg *conf.Config) []hertzconfig.Option {
	var opts []hertzconfig.Option
	if d := time.Duration(cfg.Server.ReadTimeout) * time.Second; d > 0 {
		opts = append(opts, server.WithReadTimeout(d))
	}
	if d := time.Duration(cfg.Server.WriteTimeout) * time.Second; d > 0 {
		opts = append(opts, server.WithWriteTimeout(d))
	}
	maxBody := cfg.Artifact.MaxBytes
	if cfg.Artifact.ChunkBytes > maxBody {
		maxBody = cfg.Artifact.ChunkBytes
	}
	if cfg.PluginData.MaxPayloadBytes > maxBody {
		maxBody = cfg.PluginData.MaxPayloadBytes
	}
	const maxInt = int64(^uint(0) >> 1)
	if maxBody > 0 && maxBody < maxInt {
		opts = append(opts, server.WithMaxRequestBodySize(int(maxBody)))
	}
	return opts
}

// newAgentServer 构造 agent 专用监听器（可选 TLS / mTLS）。
func newAgentServer(cfg *conf.Config, agentSvc *agentapp.Service, sqlDB *sql.DB) (*server.Hertz, error) {
	tlsConfig, err := buildAgentTLS(cfg.Agent, agentapp.NewCRLVerifier(agentSvc))
	if err != nil {
		return nil, err
	}
	base := append(hertzTransportOptions(cfg),
		server.WithHostPorts(cfg.Agent.HTTPListenAddr),
		server.WithExitWaitTime(cfg.ShutdownTimeout),
	)
	var ah *server.Hertz
	if tlsConfig != nil {
		ah = server.New(append(base, server.WithTLS(tlsConfig))...)
	} else {
		ah = server.New(base...)
	}
	ah.Use(mw.DefaultMiddleware(mw.StackConfig{
		SkipPaths:           []string{"/health", "/ping", "/buildVersion"},
		DisableResponseWrap: true,
	})...)
	// parity HTTP 入口按路由模板计数（issue #5）：agent 监听器没有全局
	// app_http_* 指标中间件，旧契约 parity 面的调用量在这里补齐。
	ah.Use(legacymetrics.ParityMiddleware())
	ah.Use(authmw.RequireAgentCertMatch(cfg.Agent.RequireClientCert))
	ah.Use(authmw.RequireAgentAuth(agentSvc, cfg.Agent.RegisterToken, cfg.Agent.OnetimeTokenOnly))

	ah.POST("/api/v1/agents/register", agenthandler.RegisterAgent)
	ah.POST("/api/v1/agents/:agent_id/heartbeat", agenthandler.Heartbeat)
	ah.GET("/api/v1/agents/:agent_id/repository-configs", repohandler.ListAgentRepositoryConfigs)
	ah.POST("/api/v1/agents/:agent_id/repository-configs/:distribution_id/ack", repohandler.AckRepositoryConfig)
	ah.GET("/api/v1/agents/:agent_id/command-tasks", commandhandler.PullAgentCommandTasks)
	ah.POST("/api/v1/agents/:agent_id/command-tasks/:action_id/result", commandhandler.ReportAgentCommandTask)
	ah.POST("/api/v1/agents/:agent_id/inventory", parityhttp.UploadInventory)
	ah.GET("/api/v1/agents/:agent_id/ops-tasks", parityhttp.PullAgentOpsTasks)
	ah.POST("/api/v1/agents/:agent_id/ops-tasks/:target_id/result", parityhttp.ReportAgentOpsTask)
	// 远程内核诊断任务（issue #9）：拉取（领取 + 卸载指令）与回传
	// （结果 / probe_unload 卸载确认），协议形态与 ops 域同构。
	ah.GET("/api/v1/agents/:agent_id/diagnosis-tasks", parityhttp.PullAgentDiagnosisTasks)
	ah.POST("/api/v1/agents/:agent_id/diagnosis-tasks/:task_id/result", parityhttp.ReportAgentDiagnosisTask)
	ah.POST("/api/v1/agents/:agent_id/metrics", parityhttp.IngestMetrics)
	ah.POST("/api/v1/agents/:agent_id/plugin-data", parityhttp.IngestPluginData)
	ah.GET("/api/v1/agents/:agent_id/artifacts/:artifact_id/download", parityhttp.AgentDownloadArtifact)
	ah.POST("/api/v1/agents/:agent_id/artifacts", parityhttp.UploadAgentArtifact)
	ah.POST("/api/v1/agents/:agent_id/cert-renew", parityhttp.RenewAgentCertificate)
	// 自助升级（self-update）：事件上报 + 清单/制品拉取（mTLS agent server 上同样可用）
	ah.POST("/api/v1/agents/:agent_id/self-update-events", parityhttp.PostSelfUpdateEvents)
	ah.GET("/api/v1/agent-releases/manifest", parityhttp.GetReleaseManifest)
	ah.GET("/api/v1/agent-releases/artifacts/:name", parityhttp.DownloadReleaseArtifact)
	health.RegisterHealthRoutes(ah, health.WithCheckers(health.NamedDBChecker("database", sqlDB)))
	return ah, nil
}

// buildAgentTLS 加载证书与客户端 CA；未配置证书时返回 nil（明文 HTTP）。
func buildAgentTLS(cfg conf.AgentConfig, crlVerifier *agentapp.CRLVerifier) (*tls.Config, error) {
	certFile := strings.TrimSpace(cfg.TLSCertFile)
	keyFile := strings.TrimSpace(cfg.TLSKeyFile)
	caFile := strings.TrimSpace(cfg.ClientCAFile)
	if certFile == "" && keyFile == "" && caFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("AGENT_TLS_CERT_FILE and AGENT_TLS_KEY_FILE must both be set")
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load agent TLS certificate: %w", err)
	}
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}
	if caFile != "" {
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read agent client CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("agent client CA file contains no certificate")
		}
		tlsConfig.ClientCAs = pool
		// TLS 层只做“提供即校验”；是否强制由 RequireAgentCertMatch 按端点决定
		// （首装注册允许无证书，注册后由服务端签发 CN=agent_id 的客户端证书）。
		tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
		if crlVerifier != nil {
			tlsConfig.VerifyConnection = crlVerifier.VerifyConnection
		}
	}
	return tlsConfig, nil
}
