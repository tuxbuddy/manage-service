# cloudwego-template 演进说明（oekit / oagentkit 接入）

> 版本：v1.4.0 · 2026-11-29  
> 目标：把原「纯 CloudWeGo 脚手架」演进为 **oekit 生产基线 + 可选 oagentkit 能力面**。

---

## 1. 现有项目总结（演进前基线）

### 1.1 定位

`cloudwego-template` 是基于 **CloudWeGo Hertz + Kitex** 的 Go 微服务脚手架：

| 能力 | 演进前实现 |
|------|-----------|
| HTTP | Hertz `server.New` + 手写 Recovery/Logger/CORS 中间件 |
| RPC | Kitex IDL 生成位（`gen/rpc` / `scripts/gen.sh`） |
| 配置 | `spf13/viper` + `configs/config.yaml` |
| 日志 | `go.uber.org/zap` 封装 `internal/pkg/logger` |
| 错误 | 自研 `AppError` + 业务码表 `internal/pkg/errors` |
| 响应 | 自研信封 `internal/pkg/resp`（code/message/data） |
| 数据 | GORM 多驱动（sqlite/mysql/postgres）+ go-redis |
| 生命周期 | `main` 里手动 `signal.Notify` + `h.Shutdown` |
| 可观测 | 无（无 metrics / tracing / healthz 统一面） |
| Agent | 无 |

### 1.2 目录骨架

```
cloudwego-template/
├── cmd/server/          # 入口 + bootstrap（手写组件装配）
├── configs/             # config.yaml(.example)
├── gen/http|rpc/        # hz / kitex 生成物
├── idl/                 # proto 契约
├── internal/
│   ├── app/             # 业务 service
│   ├── conf/            # viper 配置
│   ├── pkg/{errors,logger,resp}
│   ├── repo/{db,redis,external}
│   └── transport/http/{handler,middleware}
├── scripts/             # gen.sh / bootstrap.sh
├── Makefile · Dockerfile · scaffold.yaml
└── docs/                # DATABASE / REDIS / FEATURES / CHANGELOG
```

### 1.3 已知缺口

1. **生命周期不标准**：无就绪门、无资源逆序关闭预算、无 `GoBackground` 托管。
2. **中间件三件套手写**：与生产项目（VRMS / argus）使用的 `oekit/middleware` 标准栈不一致。
3. **日志/配置双轨**：zap + viper，与 oekit 矩阵的 `logx` / `core/config` 不对齐。
4. **错误载体分裂**：自研 `AppError` 无法被 `mw.Fail` / BizError 体系识别。
5. **无 metrics / tracing / health** 统一接入点。
6. **无 Agent 能力说明**：oagentkit 如何叠加完全缺失。

---

## 2. oekit / oagentkit 是如何被引入的（生产实证）

以下模式来自本工作区两个已上线/已合入项目，**不是文档空想**：

- **VersionReleaseManagementService**（release-admin / release-public）— 纯 oekit 微服务
- **argus-service** — oekit 基线 + oagentkit Agent 能力面

### 2.1 oekit 是什么

**oekit（Open Easy Kit）**：按能力分层的独立 Go 模块矩阵（约 23 个活跃仓），每仓独立 SemVer / CI，按需取用。

| 能力层 | 模板接入模块 | 生产用途 |
|--------|-------------|---------|
| 应用引导 | `bootstrap` | `New + Run` 生命周期、就绪门、`AddResourceTimeout` |
| 框架生态 | `hertz` · `middleware` · `kitex` | `RunServer`、标准中间件栈、RPC 桥接 |
| 数据访问 | `gormx` · `redisx` | 连接/CRUD、客户端封装（`Close(ctx)`） |
| 可观测 | `metrics` · `tracing` | Prometheus 统一抓取面、OTLP trace |
| 基础库 | `pkg` · `concurrency` · `logx` · `core` · `authx` | BizError、async.GoSafe、日志门面、config、标识校验 |
| 通信 | `httpx` | 出站 HTTP（重试/熔断/指标/链路），业务按需 |

**安装方式（两条）**：

```bash
# A. 按需单模块（推荐模板默认）
go get github.com/oekit/bootstrap@latest \
  github.com/oekit/hertz@latest \
  github.com/oekit/middleware@latest \
  github.com/oekit/logx@latest \
  github.com/oekit/core@latest \
  github.com/oekit/pkg@latest \
  github.com/oekit/concurrency@latest \
  github.com/oekit/metrics@latest \
  github.com/oekit/gormx@latest \
  github.com/oekit/redisx@latest

# B. BOM 快照（一次拉齐矩阵 CI 验证过的兼容版本；会把 go 指令抬到 ≥1.26）
go get github.com/oekit/oekit@latest
```

> **Go 版本**：oekit 框架生态模块要求 **Go ≥ 1.26**；本机工具链 1.27 满足。各仓 `go.mod` 是唯一权威。

### 2.2 oekit 标准接入骨架（模板已对齐）

```go
// 1) 配置 + 日志 + 指标（main 顶部）
cfg := config.Load()                          // oekit/core/config
logger := logx.NewSlogLogger(cfg.ServiceName) // oekit/logx
ekitmetrics.Init(cfg.ServiceName)             // oekit/metrics
hlog.SetLogger(oekithz.NewLogger(logger))     // hlog → logx 桥接

// 2) 生命周期组合根
b, _ := bootstrap.New(
    bootstrap.WithServiceName(cfg.ServiceName),
    bootstrap.WithShutdownTimeout(cfg.ShutdownTimeout),
)
b.Run(func(app *bootstrap.App) error {
    app.AddResourceTimeout("db", 5*time.Second, closeDB)

    h := server.New(server.WithHostPorts(addr), htrace.Option)
    h.Use(htrace.Middleware)
    h.Use(mw.DefaultMiddleware(mw.StackConfig{
        SkipPaths:           []string{"/healthz", "/health", "/ping", "/metrics"},
        DisableResponseWrap: true, // 本模板 resp 信封自管
    })...)
    h.Use(mw.NewPrometheusMetrics(mw.PrometheusConfig{
        Namespace: "app_http", ServiceName: cfg.ServiceName, Registry: ekitmetrics.Registry,
    }).Middleware())
    // CORS：hertz-contrib（oekit middleware 官方边界）
    // 路由 + health.RegisterHealthRoutes + /metrics
    oekithz.RunServer(app, "hertz", h, oekithz.WithOnReady(app.Ready))

    <-app.Context().Done() // ★ 长驻必须阻塞
    return nil
})
```

**硬规则（全矩阵 AGENTS.md 同源）**：

- handler 错误出口统一 `mw.Fail(ctx, c, err)`；业务错误用 `pkg/errors.BizError`。
- 禁止裸 `go func` → `concurrency/async.GoSafe`。
- 组件 `Close(ctx) error` + sync.Once；资源关停用 `AddResourceTimeout`（独立预算）。
- 日志 kv 结构化；错误字段名 `logx.ErrKey`（`"err"`）。

### 2.3 oagentkit 是什么、如何引入

**oagentkit（Open Agent Kit）**：Agent 能力矩阵（LLM / RAG / MCP / Guard / Skill / Runtime / Queue…）。

⚠️ **`github.com/oagentkit/agentkit` 兼容门面已于 v1.9.0 整仓退役**——48 个转发子包全部删除，**禁止再 require agentkit**。一律按能力拆到上游真身模块。

| 能力 | 上游模块（按需 go get） | 典型 import |
|------|------------------------|-------------|
| Agent 编排 / 路由 / 反思 | `github.com/oagentkit/agent` | `agent/reflection` `agent/router` |
| 模型客户端 / 降级链 / 预算 | `github.com/oagentkit/llm` | `llm` `llm/port` |
| 检索 / 向量库 | `github.com/oagentkit/rag` | `rag` `rag/milvus` |
| MCP 工具接入 | `github.com/oagentkit/mcpkit` | `mcpkit/mcp` |
| 脱敏 / 出口围栏 / 沙箱 | `github.com/oagentkit/guardx` | `guardx/fence` `guardx/sandbox` |
| 技能 / 打包 / 血缘 | `github.com/oagentkit/skillkit` | `skillkit/skill` |
| 文本 / 差异 / 会话 / 预算 | `github.com/oagentkit/textx` | `textx/textutil` `textx/budget` |
| 事件总线 / 进度 / 热插拔 | `github.com/oagentkit/runtime` | `runtime/progress` |
| DB 队列 / 选主 | `github.com/oagentkit/queue` | `queue/worker` |
| 观测 / 审计 / Langfuse | `github.com/oagentkit/obs` | `obs/audit` |
| 工具策略 / 调度 | `github.com/oagentkit/toolgate` | `toolgate/policy` |
| 外部工具 / SAST / 副本 | `github.com/oagentkit/tools` | `tools/workcopy` `tools/acpx` |
| 提示词 / 上下文文件 | `github.com/oagentkit/promptx` | `promptx/sysprompt` |

**分层原则（生产验证）**：

```
业务 Handler / API
    ↓
oagentkit（Agent 能力：llm/rag/guardx/...）     ← 可选层
    ↓
oekit（引导 / 中间件 / 日志 / 配置 / 数据 / 可观测）← 本模板基线
    ↓
CloudWeGo Hertz + Kitex
```

- **纯微服务**：只用 oekit（本模板默认形态）。
- **Agent 服务**：在 oekit 之上按能力 `go get` oagentkit 模块；熔断等原语仍走 `oekit/concurrency/breaker`。
- 参考实现：`argus-service/go.mod`（oagentkit + oekit 双矩阵同仓）。

### 2.4 与演进前的对照

| 维度 | 演进前 | 演进后（v1.4.0） |
|------|--------|-----------------|
| 生命周期 | 手写 signal | `bootstrap.Run` + Ready + `AddResourceTimeout` |
| 中间件 | 手写 3 个 | `mw.DefaultMiddleware` + Prometheus + CORS(contrib) |
| 日志 | zap | `logx` + hlog 桥接 |
| 配置 | viper YAML | `core/config` env 优先（12-factor），YAML 可选 |
| 错误 | AppError | `pkg/errors.BizError` + `mw.Fail` |
| 指标 | 无 | `metrics.Init` + `/metrics` |
| 健康 | 手写 /health | `health.RegisterHealthRoutes`（/ping /health /buildVersion） |
| Agent | 无 | 文档 + 可选依赖说明（oagentkit 按需叠加） |

---

## 3. 模板变量与快速使用

见 [TEMPLATE_README.md](TEMPLATE_README.md)。核心变量仍是 `project_name` / `module_name` / `server_port` 等。

---

## 4. 版本基线（写入 go.mod 的矩阵口径）

| 模块 | 版本 |
|------|------|
| bootstrap | v0.7.15 |
| hertz | v0.14.2 |
| middleware | v0.23.1 |
| logx | v0.13.0 |
| core | v0.19.0 |
| pkg | v0.62.0 |
| concurrency | v0.41.0 |
| metrics | v0.4.3 |
| gormx | v0.15.3 |
| redisx | v0.16.8 |
| httpx | v0.14.1（业务按需） |
| cloudwego/hertz | 随 oekit/hertz 传递 |

oagentkit 各模块版本以消费方 `go get @latest` 或矩阵 [versions.json](https://oagentkit.github.io/versions.json) 为准；**不要 require 已退役的 agentkit 门面**。
