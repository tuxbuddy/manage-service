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
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	hertzapp "github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	hertzconfig "github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/hlog"
	oekibootstrap "github.com/oekit/bootstrap"
	oekithz "github.com/oekit/hertz"
	"github.com/oekit/hertz/hertzotel"
	oekitkitex "github.com/oekit/kitex"
	"github.com/oekit/logx"
	ekitmetrics "github.com/oekit/metrics"
	mw "github.com/oekit/middleware"
	"github.com/oekit/tracing"
	"github.com/prometheus/client_golang/prometheus/collectors"

	async "github.com/oekit/concurrency/async"
	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	aiapp "github.com/tuxbuddy/manage-service/internal/app/ai"
	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	artifactapp "github.com/tuxbuddy/manage-service/internal/app/artifact"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	commandapp "github.com/tuxbuddy/manage-service/internal/app/command"
	eventapp "github.com/tuxbuddy/manage-service/internal/app/event"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	opsapp "github.com/tuxbuddy/manage-service/internal/app/ops"
	otelexport "github.com/tuxbuddy/manage-service/internal/app/otelexport"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	apprepo "github.com/tuxbuddy/manage-service/internal/app/repository"
	appservices "github.com/tuxbuddy/manage-service/internal/app/services"
	terminalapp "github.com/tuxbuddy/manage-service/internal/app/terminal"
	verifyapp "github.com/tuxbuddy/manage-service/internal/app/verify"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/nacosconf"
	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
	"github.com/tuxbuddy/manage-service/internal/pkg/coord"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	parityhttp "github.com/tuxbuddy/manage-service/internal/transport/http/parity"
	"github.com/tuxbuddy/manage-service/internal/transport/legacymetrics"
	"github.com/tuxbuddy/manage-service/internal/transport/rpcserver"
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
	if limit := ingestguard.Install(); limit != nil {
		logger.Info("ingest memory protection active", "cgroup_limit", limit.Limit, "go_limit", limit.GoLimit)
	}
	// hlog 桥接：Hertz 内建日志汇入 logx
	hlog.SetSilentMode(true)
	hlog.SetLogger(oekithz.NewLogger(logger))

	// Nacos 配置面首读（issue #21 判据 3）：从 dataId 拉远程配置并把**全部
	// 非敏感字段**整份应用进 cfg（启动期尚未构造连接池/监听器/中间件，
	// 远程就是启动配置的真相源；运行期热更仍受白名单约束）。首读/校验失败
	// 回落本地配置（env + CONFIG_PATH）并 warn，不阻断启动——对齐 fuxi 行为。
	// 30s 上限兜住首读退避（缺省 3 次 × 2s 基数）。
	if cfg.Nacos.ConfigEnabled {
		readCtx, cancelRead := context.WithTimeout(context.Background(), 30*time.Second)
		if applied, err := nacosconf.LoadRemote(readCtx, cfg); err != nil {
			logger.Warn("nacos remote config first read failed; falling back to local config",
				"dataId", cfg.Nacos.DataId, logx.ErrKey, err)
		} else if len(applied) > 0 {
			logger.Info("nacos remote config applied", "dataId", cfg.Nacos.DataId, "fields", applied)
		}
		cancelRead()
	}

	// 多副本 per-replica /data 卷的跨副本文件读取/删除（issue #180）。
	// 未配置 STORAGE_PEER_DISCOVERY 时保持本地语义。
	peerfs.Configure(peerfs.Config{
		Secret: cfg.Auth.JWTSecret,
		Roots: []string{
			cfg.Artifact.Root, cfg.Repository.PublishRoot,
			cfg.AI.AttachmentDir, cfg.Release.Dir,
		},
		Discovery: os.Getenv("STORAGE_PEER_DISCOVERY"),
		Port:      strconv.Itoa(cfg.Server.Port),
	})
	if peerfs.Enabled() {
		logger.Info("peerfs enabled", "discovery", os.Getenv("STORAGE_PEER_DISCOVERY"))
	}
	// 文件型数据后端（运维物料 / AI 附件 / agent 发布物）：缺省本地目录，
	// BLOB_DRIVER=s3 时改走 S3 兼容对象存储；库里旧的本地绝对路径引用仍按
	// 本地文件读取（读按 ref 形态分派）。
	if err := blob.Configure(blob.Config{
		Driver: cfg.Blob.Driver,
		S3: blob.S3Config{
			Endpoint:           cfg.Blob.S3.Endpoint,
			Region:             cfg.Blob.S3.Region,
			Bucket:             cfg.Blob.S3.Bucket,
			AccessKey:          cfg.Blob.S3.AccessKey,
			SecretKey:          cfg.Blob.S3.SecretKey,
			Prefix:             cfg.Blob.S3.Prefix,
			UsePathStyle:       cfg.Blob.S3.UsePathStyle,
			InsecureSkipVerify: cfg.Blob.S3.InsecureSkipVerify,
		},
	}); err != nil {
		logger.Error("blob storage init failed", logx.ErrKey, err)
		return err
	}
	if blob.Enabled() {
		logger.Info("blob storage backend enabled", "driver", cfg.Blob.Driver,
			"bucket", cfg.Blob.S3.Bucket, "prefix", cfg.Blob.S3.Prefix)
	}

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

		// Nacos 配置热更监听（issue #21 判据 3）：Listen 挂在 app 生命周期
		// ctx 上，关停即摘除订阅。注册失败只 warn——热更失效但首读值继续
		// 生效，不阻断启动。
		if err := nacosconf.WatchRemote(app.Context(), cfg); err != nil {
			logger.Warn("nacos config watch failed; hot reload disabled",
				"dataId", cfg.Nacos.DataId, logx.ErrKey, err)
		}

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
		} else {
			logger.Info("redis not configured; using process-local in-memory cache (single replica)")
		}

		// --- HTTP ---
		addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
		htrace := hertzotel.NewServerTracing()
		h := server.New(append(hertzTransportOptions(cfg),
			server.WithHostPorts(addr),
			server.WithExitWaitTime(cfg.ShutdownTimeout),
			// issue #77：方法不匹配走 405 + Allow（hertz 缺省把它也当 404）。
			server.WithHandleMethodNotAllowed(true),
			htrace.Option,
		)...)
		// 来源解析（manage-service#64）：Hertz 默认信任 0.0.0.0/0——任何
		// 客户端可用 X-Forwarded-For / X-Real-IP 改写 ClientIP()，审计来源
		// 不可采信。改为显式可信代理网段：连接来源落在网段内才采信转发链
		// 头，其余一律取 TCP 对端地址。agent 专用监听器无代理层，可信网段
		// 恒为空（来源恒为 TCP 对端）。
		clientIPFunc := hertzapp.ClientIPWithOption(hertzapp.ClientIPOptions{
			RemoteIPHeaders: []string{"X-Forwarded-For", "X-Real-IP"},
			TrustedCIDRs:    parseTrustedProxyCIDRs(cfg.Server.TrustedProxyCIDRs),
		})
		h.SetClientIPFunc(clientIPFunc)

		// 标准栈：TraceID → Recovery → AccessLog（DisableResponseWrap：resp 信封自管）
		skip := []string{"/healthz", "/readyz", "/version", "/status", "/metrics"}
		h.Use(htrace.Middleware)
		// 安全响应头（issue #73）：CSP 缺省 Report-Only 观察
		//（SECURITY_CSP_MODE=report-only|enforce|off），nosniff /
		// Referrer-Policy / Permissions-Policy 随总开关下发；文档页内联
		// 脚本按运行时计算的 sha256 放行（全局 script-src 不含 unsafe-inline）。
		secHeaders, err := authmw.NewSecurityHeaders(authmw.SecurityConfig{
			Enabled:      cfg.Security.Enabled,
			CSPMode:      cfg.Security.CSPMode,
			HSTS:         cfg.Security.HSTS,
			ScriptHashes: []string{parityhttp.OpenAPIDocsScriptHash()},
		})
		if err != nil {
			logger.Error("invalid security headers config", logx.ErrKey, err)
			return err
		}
		h.Use(secHeaders)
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

		// CORS（issue #28）：CORS_ALLOW_ORIGINS 显式白名单才装配中间件（装配
		// 逻辑在 authmw.NewCORS，oekit middleware 官方边界 = hertz-contrib）；
		// 空 = 不装配，跨域请求拿不到任何 Access-Control-Allow-* 头、浏览器侧
		// 明确拒绝——不再静默回落 "*"。生产模式对「空白单」与「通配 *」打
		// 显式启动告警（issue #28 判据 3）。
		corsHandler, corsReport, err := authmw.NewCORS(authmw.CORSConfig{
			AllowOrigins: cfg.CORSAllowOrigins,
			Release:      strings.EqualFold(strings.TrimSpace(cfg.Server.Mode), "release"),
		})
		if err != nil {
			logger.Error("invalid CORS_ALLOW_ORIGINS", logx.ErrKey, err)
			return err
		}
		for _, warning := range corsReport.Warnings {
			logger.Warn(warning)
		}
		if corsHandler != nil {
			h.Use(corsHandler)
		}

		// /metrics 抓取鉴权（issue #66）：METRICS_TOKEN 缺省 = 端点关闭
		//（未带凭据恒非 200，NodePort 外泄面收口）；配置后要求
		// Authorization: Bearer <token>。/metrics 在 RequireAuth 豁免清单
		// 里（抓取面不依赖控制台会话），由本中间件单独守门。
		if strings.TrimSpace(cfg.Metrics.Token) == "" {
			logger.Warn("METRICS_TOKEN is not set; /metrics is disabled " +
				"(issue #66) — set METRICS_TOKEN to enable authenticated Prometheus scraping")
		}
		h.Use(authmw.MetricsAuth(cfg.Metrics.Token))

		// 请求体早拒（issue #102）：传输层在进入 handler/中间件链之前就把
		// 整个请求体缓冲进内存，全局上限（物料单文件上限，缺省 2 GiB）覆盖
		// 每条路由——免鉴权端点也吃得起一次 2 GiB 缓冲。本中间件只看
		// Content-Length，对无需大体的路由提前 413；大体积上传面豁免
		//（上限由业务层与传输层各自把关）。挂载位置尽量靠前（越早越省）。
		h.Use(authmw.BodySizeGuard(earlyBodyLimit(cfg), bigBodyExempt))

		// 认证：登录 / 健康检查 / agent 接入端点之外的请求都要求 Bearer token
		// 或 Cookie 会话（AUTH_COOKIE_ENABLED，见 RequireAuth）。
		// agent 接入端点由 agent 协议鉴权（注册令牌 / 后续 mTLS）。
		h.Use(authmw.RequireAuth(authSvc, func(c *hertzapp.RequestContext) bool {
			path := string(c.Path())
			switch path {
			// 统一运维接口公开：/healthz、/readyz、/version、/status。
			case "/healthz", "/readyz", "/version", "/status", "/metrics", "/api/v1/auth/login",
				// 登出幂等且无危险副作用：未登录调用也返回成功并尽力清 Cookie。
				"/api/v1/auth/logout",
				"/api/v1/agent-ca/crl", "/api/v1/agent-ca/cert",
				// 机读 API 契约公开发布（issue #16）：消费方免凭据拉取做对账。
				"/api/v1/openapi.json", "/api/v1/openapi/docs",
				// OIDC 登录面（issue #23）：跳转/回调/登出联动均为公开端点
				// （回调的安全性由 state 单次消费 + PKCE + nonce 保证）。
				"/api/v1/auth/oidc/status", "/api/v1/auth/oidc/login",
				"/api/v1/auth/oidc/callback", "/api/v1/auth/oidc/backchannel-logout",
				"/api/v1/auth/oidc/logout", "/api/v1/auth/oidc/logout/callback",
				// Ark 专用令牌由 handler 校验，控制台会话不能访问。
				"/internal/v1/ark/access",
				// 外部告警入站（issue #38）：Alertmanager / Prometheus 无控制台
				// JWT，改由 handler 内校验共享令牌（ALERT_INBOUND_TOKEN）。
				"/api/v1/integrations/alertmanager", "/api/v1/integrations/prometheus":
				return true
			}
			// 已发布仓库的只读文件面：节点按 URL 直接拉取（不经过控制台鉴权）
			if strings.HasPrefix(path, "/repo/") {
				return true
			}
			// 副本间文件面：handler 内以 HMAC 签名校验（peerfs），不走用户会话。
			if strings.HasPrefix(path, "/internal/peerfs/") {
				return true
			}
			// agent 自助升级的清单与制品直链：公开只读 —— 清单条目自带 ed25519 签名，
			// 制品由 agent 侧 sha256 必填校验兜底，信任锚不在传输路径（仅放行 GET，
			// 发布面 POST 仍走控制台 JWT）。
			// 注意不能按 /api/v1/agent-releases/ 前缀整段放行：控制台状态接口
			// /api/v1/agent-releases/status 也在该前缀下，跳过 RequireAuth 会让
			// handler 的 requireUser 恒判未登录（401 login required），前端把 401
			// 当作会话失效并登出——表现为打开主机详情/升级状态即被踢回登录页。
			if isPublicReleaseRead(string(c.Method()), path) {
				return true
			}
			// 远程 repository-node worker：由节点 token 在 handler 内校验。
			if strings.HasPrefix(path, "/api/v1/repository-node/") {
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
		h.Use(authmw.IngestGuard())
		h.Use(authmw.AgentTraffic())
		h.Use(authmw.Audit(auditSvc))

		// 业务写接口幂等键（issue #29）：命令下发 / 运维任务创建重试 /
		// 仓库任务重试取消——带 Idempotency-Key 的重复请求回放首次响应。
		// 注册在鉴权之后（作用域需要操作者身份）、审计之内（回放同样留痕）。
		h.Use(authmw.Idempotency(dao.NewIdempotencyRepository(), authmw.IdempotencyConfig{
			Retention: time.Duration(cfg.Idempotency.RetentionHours) * time.Hour,
		}))

		// 全量业务路由（IDL + parity + 文件镜像 + 健康/指标）：
		// 与路由清单采集共用 RegisterMainRoutes（issue #13），保证 docs/routes.json
		// 与真实注册一致。
		RegisterMainRoutes(h, MainRouteDeps{
			PublishRoot:     cfg.Repository.PublishRoot,
			MaxPackageBytes: cfg.Repository.MaxPackageBytes,
			HealthDB:        sqlDB,
		})
		// 未知路由 / 方法不匹配的统一 JSON 信封出口（issue #77）：
		// 404 {code:1004,"route not found"} / 405 {code:1010} + Allow 头。
		authmw.RegisterFallbackHandlers(h)
		if strings.TrimSpace(cfg.Repository.SigningKeyFile) == "" {
			logger.Warn("REPOSITORY_SIGNING_KEY_FILE is not set; published repository metadata will be unsigned")
		}

		startBackgroundWorkers(app, cfg, logger, auditSvc, commandSvc)

		// 就绪门：TCP 可建连后置 Ready（接入 NNS / K8s readiness 时生效）
		oekithz.RunServer(app, "hertz", h, oekithz.WithOnReady(func(ctx context.Context) {
			app.Ready()
			logger.Info("server ready", "addr", addr)
		}))

		// agent 专用监听器：可选 TLS / mTLS，只暴露 agent 接入端点。
		// 传输安全告警（issue #34 判据 1）：release 模式「开了监听器但没配
		// TLS」已被 conf.validateProduction 拒绝（启动失败），这里覆盖的是
		// debug/dev 明文监听；未开专用监听器时 agent 端点走主监听器明文面，
		// release 下显式提示需网关侧 TLS 终结。
		if strings.TrimSpace(cfg.Agent.HTTPListenAddr) != "" {
			if strings.TrimSpace(cfg.Agent.TLSCertFile) == "" {
				logger.Warn("agent listener serves plaintext HTTP (AGENT_TLS_CERT_FILE/AGENT_TLS_KEY_FILE unset): " +
					"X-Agent-Token travels in clear text — configure agent TLS before exposing this port beyond localhost")
			}
		} else if strings.EqualFold(strings.TrimSpace(cfg.Server.Mode), "release") {
			logger.Warn("AGENT_HTTP_LISTEN_ADDR is empty; agent endpoints are served on the main " +
				"listener — X-Agent-Token is unencrypted unless a TLS-terminating gateway fronts it")
		}
		if strings.TrimSpace(cfg.Agent.HTTPListenAddr) != "" {
			agentServer, err := newAgentServer(cfg, agentSvc, sqlDB)
			if err != nil {
				logger.Error("init agent server failed", logx.ErrKey, err)
				return err
			}
			oekithz.RunServer(app, "hertz-agent", agentServer, oekithz.WithOnReady(func(ctx context.Context) {
				logger.Info("agent server ready", "addr", cfg.Agent.HTTPListenAddr,
					"tls", strings.TrimSpace(cfg.Agent.TLSCertFile) != "",
					"mtls", cfg.Agent.RequireClientCert)
			}))
		} else if cfg.Agent.TLSCertFile != "" || cfg.Agent.ClientCAFile != "" {
			logger.Warn("agent TLS/mTLS files are configured but AGENT_HTTP_LISTEN_ADDR is empty; ignored")
		}

		// --- 对内 Kitex RPC 服务面（服务间调用；issue #19/#35）---
		//
		// 与对外 Hertz 面分端口：HTTP 8080 / RPC 9090（平台口径）。
		// 发现名 manage-service-rpc，与 HTTP 发现名 manage-service 分离。
		//
		// 生命周期要点：
		//   - 注册延迟到就绪门之后（RPC 端口探活可建连 → 才进注册中心），
		//     避免「注册了但还连不上」的窗口；
		//   - 关停序：反注册先于 server 关闭（app.AddResource 按逆序释放），
		//     否则调用方会在关停窗口打到已死实例。
		if cfg.RPC.Enabled {
			rpcSrv, err := rpcserver.New(rpcserver.Options{
				Config:   cfg,
				Services: appservices.Get(),
				// 服务身份校验（issue #19 判据 4）与 HTTP 面共用同一认证服务实例
				// （服务账号库、缓存失效口径同源）。
				Auth:   authSvc,
				Logger: logger,
			})
			if err != nil {
				logger.Error("init rpc server failed", logx.ErrKey, err)
				return err
			}
			// 反注册：挂在 app 资源链上，先于 kitex server 关闭执行。
			app.AddResourceTimeout("rpc-nns-deregister", 5*time.Second, func(ctx context.Context) error {
				return rpcSrv.Deregister(ctx)
			})
			app.AddResourceTimeout("rpc-nns-close", 5*time.Second, func(ctx context.Context) error {
				return rpcSrv.Stop(ctx)
			})
			oekitkitex.RunServer(app, "kitex-rpc", rpcSrv.Server(),
				oekitkitex.WithOnReady(func(ctx context.Context) {
					// 就绪门之后再注册进 NNS：此时 RPC 端口已可建连。
					if err := rpcSrv.Register(ctx); err != nil {
						logger.Error("rpc register to nns failed", logx.ErrKey, err)
						return
					}
					logger.Info("rpc server ready", "addr", rpcAddrString(cfg))
				}))
		} else {
			logger.Info("rpc service face is disabled (RPC_ENABLED not set)")
		}

		logger.Info("server starting", "addr", addr)
		<-app.Context().Done()
		logger.Info("server stopped")
		return nil
	})
}

// rpcAddrString 返回 RPC 监听地址的可读形态（仅日志用）。
func rpcAddrString(cfg *conf.Config) string {
	host := cfg.RPC.Host
	if host == "" {
		host = "0.0.0.0"
	}
	return net.JoinHostPort(host, strconv.Itoa(cfg.RPC.Port))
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
	if err := db.StartupMigrate(cfg.Server.Mode); err != nil {
		logger.Error("startup migration failed", logx.ErrKey, err)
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
	// 内置上游模板（OpenCloudOS/CentOS/Rocky/Alma/Ubuntu/Debian 等）同样按名称幂等种子。
	if created, err := apprepo.SeedBuiltinUpstreamProfiles(context.Background()); err != nil {
		logger.Error("seed builtin upstream profiles failed", logx.ErrKey, err)
		return nil, svcDeps{}, err
	} else if created > 0 {
		logger.Info("builtin upstream profiles seeded", "count", created)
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
	ingestguard.ConfigureTraffic(sqlDB, db.GetDB().Name())
	// 固定逻辑标签，避免向 /metrics 输出数据库名、SQLite 路径或连接串。
	registry := ekitmetrics.Registry
	poolStats := collectors.NewDBStatsCollector(sqlDB, "manage")
	if err := registry.Register(poolStats); err != nil {
		_ = sqlDB.Close()
		return nil, svcDeps{}, fmt.Errorf("register database pool metrics: %w", err)
	}
	app.AddResourceTimeout("database", 5*time.Second, func(ctx context.Context) error {
		registry.Unregister(poolStats)
		return sqlDB.Close()
	})
	// Resources close in reverse registration order. Allow retries to finish
	// while the connection pool is still available.
	app.AddResourceTimeout("audit-drain", 25*time.Second, auditsvc.Drain)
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
	// 轻量分层（简易监控去 ClickHouse）：5m/1h rollup 汇总 + 过期清理。
	// ClickHouse 面启用时 worker 内部让位。
	async.GoSafeLabeled("metric-rollup", func() { metricsvc.NewService().RunRollup(app.Context(), logger) })
	// 远程终端保留期（输入/输出与会话行清理，TERMINAL_RETENTION_DAYS 缺省
	// 7 天）+ 空闲兜底关闭（浏览器轮询停更超 TERMINAL_IDLE_TIMEOUT_MIN 缺省
	// 30 分钟，issue #95/#96：从 AgentWork 请求路径移出的 30s 后台巡检）。
	async.GoSafeLabeled("terminal-retention", func() { terminalapp.NewService().RunRetention(app.Context(), logger) })
	// bpf 遥测保留期（issue #8）：直方图/内核事件过期行清理。
	async.GoSafeLabeled("bpf-telemetry-retention", func() { bpftelemetry.NewService().RunRetention(app.Context(), logger) })
	// OTel 语义导出（issue #39）：缺省关闭（OTEL_EXPORT_ENABLED=false →
	// New 返回 nil，不拉起任何协程，零行为变化）；开启后周期导出指标与
	// 内核事件（有界队列 + 丢弃计数，背压不反压摄取/查询路径）。
	if exp := otelexport.New(cfg.OTelExport); exp != nil {
		async.GoSafeLabeled("otel-exporter", func() { exp.Run(app.Context()) })
	}
	// 制品保留期（issue #53）：过期制品（行 + CAS 文件）、停滞的分片上传会话、
	// 崩溃残留的临时文件。人工上传的运维物料不带过期时刻，不在清理范围。
	async.GoSafeLabeled("artifact-retention", func() { artifactapp.NewService().RunRetention(app.Context(), logger) })
	async.GoSafeLabeled("audit-retention", func() { auditSvc.RunRetention(app.Context(), cfg.Audit.RetentionDays, logger) })
	// 幂等键记录 TTL 清理（issue #29）：过期行（含崩溃残留的 in-progress）
	// 按保留期删除，过期后同键视为新请求。
	async.GoSafeLabeled("idempotency-retention", func() {
		runIdempotencyRetention(app.Context(), cfg, logger)
	})
	async.GoSafeLabeled("command-reaper", func() { commandSvc.RunReaper(app.Context()) })
	async.GoSafeLabeled("ops-reaper", func() { opsapp.NewService().RunReaper(app.Context()) })
	// 诊断任务收割（issue #9）：租约超时落 unknown 并在下次 Pull 派发卸载
	// 指令；未领取超时直接失败（探针从未挂载，无副作用）。
	async.GoSafeLabeled("diagnosis-reaper", func() {
		parityhttp.DiagnosisReaper(app.Context())
	})
	// HTTP 处置与后台评估分别拥有通知队列。前者随应用退出，后者随
	// 每轮领导租约退出，禁止旧任期的异步任务继续向外发送。
	if services := appservices.Get(); services != nil && services.Alert != nil {
		notifyCtx, stop := context.WithCancel(app.Context())
		wait := services.Alert.StartNotificationWorkers(notifyCtx)
		app.AddResourceTimeout("alert-notifications", 5*time.Second, func(context.Context) error {
			stop()
			wait()
			return nil
		})
	}
	// 告警评估引擎（issue #10）：周期评估规则（去重/冷却防风暴）、L1→L2
	// 联动任务的完成回写与终态告警保留期清理。
	// issue #22：评估会产生告警实例与自动诊断任务（创建副作用）⇒ 领导门，
	// 非 leader 副本跳过；coordination.enabled=false 时回退全副本执行。
	async.GoSafeLabeled("alert-evaluator", func() {
		beat := alertLeaseInterval(cfg)
		coord.Supervise(app.Context(),
			coord.New("alert-evaluator", coord.LeaderTTL(beat)),
			beat,
			func(ctx context.Context) { alertapp.NewService().RunEvaluator(ctx, logger) })
	})
	// CVE 定时扫描（TuxBuddy#32 分期 1）：vuln.scan_enabled 且 interval>0
	// 才留调度 goroutine，缺省关=零后台任务零外呼；热启用需重启。
	// 多副本下走领导门，与告警评估同语义（扫描会外呼 OSV + 写 findings）。
	if cfg.Vuln.ScanEnabled && cfg.Vuln.ScanIntervalHours > 0 {
		interval := time.Duration(cfg.Vuln.ScanIntervalHours) * time.Hour
		async.GoSafeLabeled("vuln-scan-scheduler", func() {
			coord.Supervise(app.Context(),
				coord.New("vuln-scan-scheduler", coord.LeaderTTL(interval)), interval,
				func(ctx context.Context) { appservices.Get().Vuln.RunScheduler(ctx, logger) })
		})
	}
	// 基线定时扫描（TuxBuddy#35 一期）：baseline.scan_enabled 且 interval>0
	// 才留调度 goroutine，缺省关=零触发零后台任务；热启用需重启。
	// 多副本下走领导门，与 vuln 调度同语义（触发会写 ops 任务 + findings）。
	if cfg.Baseline.ScanEnabled && cfg.Baseline.ScanIntervalHours > 0 {
		interval := time.Duration(cfg.Baseline.ScanIntervalHours) * time.Hour
		async.GoSafeLabeled("baseline-scan-scheduler", func() {
			coord.Supervise(app.Context(),
				coord.New("baseline-scan-scheduler", coord.LeaderTTL(interval)), interval,
				func(ctx context.Context) { appservices.Get().Baseline.RunScheduler(ctx, logger) })
		})
	}
	// 作业定时调度：到期调度触发 Playbook 执行；L2+ 需人工审批的调度跳过。
	// 多副本下走领导门，避免重复触发。
	async.GoSafeLabeled("job-scheduler", func() {
		coord.Supervise(app.Context(),
			coord.New("job-scheduler", coord.LeaderTTL(time.Minute)), time.Minute,
			func(ctx context.Context) { appservices.Get().Job.RunScheduler(ctx, logger) })
	})
	// 补丁定时评估：到期调度触发基线评估（写 run/assessment 行）。
	async.GoSafeLabeled("patch-scheduler", func() {
		coord.Supervise(app.Context(),
			coord.New("patch-scheduler", coord.LeaderTTL(time.Minute)), time.Minute,
			func(ctx context.Context) { appservices.Get().Patch.RunScheduler(ctx, logger) })
	})
	// issue #22：节点任务 requeue 有「读-改」竞态（双副本并发会把刚被
	// 领取的任务打回 pending）⇒ 领导门。
	async.GoSafeLabeled("node-task-reaper", func() {
		coord.Supervise(app.Context(),
			coord.New("node-task-reaper", coord.LeaderTTL(time.Minute)), time.Minute,
			func(ctx context.Context) { apprepo.Default().RunNodeTaskReaper(ctx, logger) })
	})
	// 修复效果验证 worker（issue #31，闭环第 8 阶段）：采基线 → 到点采
	// 验证窗 → 判定落结构化证据。状态推进全 CAS，多副本并发安全（run-everywhere）。
	async.GoSafeLabeled("verification-worker", func() {
		verifyapp.NewService().RunWorker(app.Context(), logger)
	})
	// 仓库控制面租约清理（持有者崩溃后的过期残留行）。
	async.GoSafeLabeled("repo-lease-reaper", func() { apprepo.Default().RunLeaseReaper(app.Context(), logger) })
	// 仓库定时同步调度器（随进程生命周期退出）。
	// issue #22：定时同步会创建 sync 任务（创建副作用）⇒ 领导门，
	async.GoSafeLabeled("repo-scheduler", func() {
		coord.Supervise(app.Context(),
			coord.New("repo-scheduler", coord.LeaderTTL(30*time.Second)), 30*time.Second,
			func(ctx context.Context) { apprepo.Default().RunScheduler(ctx, logger) })
	})
	// 出站变更事件（issue #18）：Webhook 投递 worker + 节点在线/任务终态巡检。
	// 离线阈值与 agent 域同源（Agent.OfflineThresholdSec，缺省 180s）。
	async.GoSafeLabeled("event-dispatcher", func() {
		eventapp.Default().RunDispatcher(app.Context(), cfg.Event)
	})
	async.GoSafeLabeled("event-watchers", func() {
		threshold := time.Duration(cfg.Agent.OfflineThresholdSec) * time.Second
		eventapp.Default().RunWatchers(app.Context(), cfg.Event, threshold)
	})
	// 中继证书自动续签（manage-service#81）：开关关闭时零协程/零 ticker；
	// 开启后随领导门运行（多副本只由 leader 扫描续签，避免重复签发）。
	if cfg.Relay.CertIssuanceEnabled {
		async.GoSafeLabeled("relay-cert-renewer", func() {
			coord.Supervise(app.Context(),
				coord.New("relay-cert-renewer", coord.LeaderTTL(5*time.Minute)), 5*time.Minute,
				func(ctx context.Context) { appservices.Get().Relay.RunCertificateRenewer(ctx, logger) })
		})
	}
	// 中继 OPEN 审计保留期清理（manage-service#82）：关闭时零协程/零存储。
	if cfg.Relay.AuditEnabled {
		async.GoSafeLabeled("relay-audit-retention", func() {
			appservices.Get().Relay.RunAuditRetention(app.Context(), logger)
		})
	}
	// manage-service 内置中继入口（manage-service#83）：开关关闭时零 goroutine/零监听/零上游连接。
	if cfg.Relay.IngressEnabled {
		async.GoSafeLabeled("relay-ingress", func() {
			appservices.Get().Relay.RunIngressManager(app.Context(), logger)
		})
	}
}

// On shared databases, renew early enough to hand over within a normal
// evaluation interval. Supervise renews independently of the scan loop.
// SQLite is the single-instance deployment. Avoid extra lease writes there.
func alertLeaseInterval(cfg *conf.Config) time.Duration {
	period := alertEvalInterval(cfg)
	switch strings.ToLower(strings.TrimSpace(cfg.Database.Driver)) {
	case "mysql", "postgres", "postgresql":
		return min(5*time.Second, period/5)
	}
	return period
}

// alertEvalInterval uses the same bounds as the evaluator.
func alertEvalInterval(cfg *conf.Config) time.Duration {
	sec := cfg.Alert.EvalIntervalSec
	if sec <= 0 {
		sec = 60
	}
	if sec < 10 {
		sec = 10
	}
	if sec > 3600 {
		sec = 3600
	}
	return time.Duration(sec) * time.Second
}

// runIdempotencyRetention 每小时清理过期的幂等键记录（issue #29 判据：
// 保留期 + TTL 后过期语义）。表只增不减会随批次下发无限增长。
func runIdempotencyRetention(ctx context.Context, cfg *conf.Config, logger logx.Logger) {
	retention := time.Duration(cfg.Idempotency.RetentionHours) * time.Hour
	if retention <= 0 {
		retention = 24 * time.Hour
	}
	store := dao.NewIdempotencyRepository()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			deleted, err := store.DeleteExpired(ctx, time.Now().UTC())
			if err != nil {
				logger.Warn("idempotency retention failed", "error", err.Error())
				continue
			}
			if deleted > 0 {
				logger.Info("idempotency retention purged records", "rows", deleted)
			}
		}
	}
}

// parseTrustedProxyCIDRs 把配置的网段列表解析为 CIDR（manage-service#64）；
// 非法网段跳过并打告警（配置错误可见，不静默）。
func parseTrustedProxyCIDRs(raws []string) []*net.IPNet {
	var out []*net.IPNet
	for _, raw := range raws {
		_, cidr, err := net.ParseCIDR(strings.TrimSpace(raw))
		if err != nil {
			hlog.Errorf("bootstrap: invalid SERVER_TRUSTED_PROXY_CIDRS entry %q: %v", raw, err)
			continue
		}
		out = append(out, cidr)
	}
	return out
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

// earlyBodyGuardFloor 是非上传路由早拒下限（issue #102）：覆盖分片上传
// （8 MiB 缺省）、插件数据（20 MiB 缺省）等最大常规载荷并留余量。
const earlyBodyGuardFloor int64 = 32 << 20

// earlyBodyLimit 返回 Content-Length 早拒阈值：取 floor 与各常规大体载荷
// 上限的最大者（配置放大载荷时早拒阈值跟随放大，不误伤）。
func earlyBodyLimit(cfg *conf.Config) int64 {
	limit := earlyBodyGuardFloor
	if cfg.Artifact.ChunkBytes > limit {
		limit = cfg.Artifact.ChunkBytes
	}
	if cfg.PluginData.MaxPayloadBytes > limit {
		limit = cfg.PluginData.MaxPayloadBytes
	}
	return limit
}

// bigBodyExempt 判断是否豁免早拒的大体积上传路由（issue #102）：
// 物料 multipart（上限 ARTIFACT_MAX_BYTES 缺省 2 GiB）、物料分片
// PUT（单分片上限）、发布制品（RELEASE_MAX_ARTIFACT_BYTES 缺省 512 MiB）、
// 节点物料 multipart。其余路由 Content-Length 超过 earlyBodyLimit 即 413。
func bigBodyExempt(method, path string) bool {
	if method != "POST" && method != "PUT" {
		return false
	}
	if path == "/api/v1/artifacts" || path == "/api/v1/agent-releases/artifacts" {
		return true
	}
	if method == "PUT" && strings.HasPrefix(path, "/api/v1/artifacts/uploads/") &&
		strings.Contains(path, "/chunks/") {
		return true
	}
	return agentArtifactUploadPath(path)
}

// agentArtifactUploadPath 判断是否节点物料上传路由（主/agent 两监听器同模板）：
// POST /api/v1/agents/:id/artifacts。
func agentArtifactUploadPath(path string) bool {
	if !strings.HasPrefix(path, "/api/v1/agents/") || !strings.HasSuffix(path, "/artifacts") {
		return false
	}
	rest := strings.TrimPrefix(path, "/api/v1/agents/")
	id, _, ok := strings.Cut(rest, "/")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(id, 10, 64)
	return err == nil && id != "0"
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
		// issue #77：与主监听器同口径——方法不匹配回 405 + Allow。
		server.WithHandleMethodNotAllowed(true),
	)
	// 节点直连面请求体上限（issue #102，AGENT_HTTP_MAX_BODY_BYTES）：缺省
	// 0 = 沿用全局上限（保持现状）；配置后（建议 32 MiB，覆盖 plugin-data
	// 最大合法载荷）收紧 agent 监听器——节点面没有 nginx client_max_body_size
	// 挡板，这是「一个异常客户端能吃掉多少内存」的主闸。
	if cfg.Agent.HTTPMaxBodyBytes > 0 {
		base = append(base, server.WithMaxRequestBodySize(int(cfg.Agent.HTTPMaxBodyBytes)))
	}
	var ah *server.Hertz
	if tlsConfig != nil {
		ah = server.New(append(base, server.WithTLS(tlsConfig))...)
	} else {
		ah = server.New(base...)
	}
	// agent 专用监听器无代理层（直连节点），转发链头一律不采信（#64）。
	ah.SetClientIPFunc(hertzapp.ClientIPWithOption(hertzapp.ClientIPOptions{
		RemoteIPHeaders: []string{"X-Forwarded-For", "X-Real-IP"},
		TrustedCIDRs:    nil,
	}))
	ah.Use(mw.DefaultMiddleware(mw.StackConfig{
		SkipPaths:           []string{"/healthz", "/readyz", "/version", "/status"},
		DisableResponseWrap: true,
	})...)
	// parity HTTP 入口按路由模板计数（issue #5）：agent 监听器没有全局
	// app_http_* 指标中间件，旧契约 parity 面的调用量在这里补齐。
	ah.Use(legacymetrics.ParityMiddleware())
	// 请求体早拒（issue #102）：与主监听器同口径，节点直连面同样只对
	// 非上传路由按 Content-Length 提前 413。
	ah.Use(authmw.BodySizeGuard(earlyBodyLimit(cfg), bigBodyExempt))
	ah.Use(authmw.RequireAgentCertMatch(cfg.Agent.RequireClientCert))
	ah.Use(authmw.RequireAgentAuth(agentSvc, cfg.Agent.RegisterToken, cfg.Agent.OnetimeTokenOnly))
	ah.Use(authmw.IngestGuard())
	ah.Use(authmw.AgentTraffic())

	// agent 接入端点路由：与路由清单采集共用 RegisterAgentRoutes（issue #13）。
	RegisterAgentRoutes(ah, sqlDB)
	// 未知路由 / 方法不匹配的统一 JSON 信封出口（issue #77，与主监听器一致）。
	authmw.RegisterFallbackHandlers(ah)
	return ah, nil
}

// isPublicReleaseRead 判断 /api/v1/agent-releases/ 下可跳过控制台鉴权的公开只读端点：
// 仅自助升级清单（精确匹配）与制品直链（artifacts/<name>）。同前缀下的控制台
// 状态接口 /api/v1/agent-releases/status 不在其中——它依赖 RequireAuth 注入用户，
// 跳过会让 handler 恒返回 401 login required 并触发控制台误登出。
func isPublicReleaseRead(method, path string) bool {
	if strings.ToUpper(strings.TrimSpace(method)) != "GET" {
		return false
	}
	return path == "/api/v1/agent-releases/manifest" ||
		strings.HasPrefix(path, "/api/v1/agent-releases/artifacts/")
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
