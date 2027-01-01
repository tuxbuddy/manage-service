# docs/ - 文档目录

此目录存放项目文档。

## 必读

- **[OEKIT_OAGENTKIT.md](OEKIT_OAGENTKIT.md)** — oekit / oagentkit 接入方式与模板演进总结（v1.4）
- [CHANGELOG.md](CHANGELOG.md) — 版本变更（含 v1.4 oekit 演进）

## 其余

- [DATABASE.md](DATABASE.md) / [REDIS.md](REDIS.md) / [FEATURES.md](FEATURES.md)
- [TELEMETRY_STORAGE.md](TELEMETRY_STORAGE.md) — 遥测存储设计：分层 / schema / TTL / 降采样 / 桶合并与分位口径（ADR-0002）
- [OTEL_EXPORT.md](OTEL_EXPORT.md) — 指标与内核事件的 OpenTelemetry 语义导出：映射表 / 开关 / 背压（issue #39）
- [AGENT_REGISTRATION.md](AGENT_REGISTRATION.md) — agent 注册凭据（一次性令牌 / 共享令牌）适用场景与迁移
- [AUTH_COOKIE_SESSION.md](AUTH_COOKIE_SESSION.md) — 控制台 HttpOnly Cookie 会话与 CSRF 双提交（issue #3 后端配套，默认关闭）
- [OBJECT_STORAGE.md](OBJECT_STORAGE.md) — 文件型数据（运维物料 / AI 附件 / agent 发布物）的 S3 兼容对象存储后端：配置、ref 语义、行为差异
- [OPENAPI.md](OPENAPI.md) / [openapi.json](openapi.json) — 对外机读 API 契约（issue #16，`GET /api/v1/openapi.json`）
- API / 架构 / 部署等可按需增补

## 目录结构建议

```
docs/
├── OEKIT_OAGENTKIT.md  # oekit/oagentkit 接入（必读）
├── CHANGELOG.md
├── DATABASE.md
├── REDIS.md
├── FEATURES.md
├── api/            # API 文档
│   └── swagger.yaml
├── architecture/   # 架构文档
├── deployment/     # 部署文档
└── development/    # 开发指南
```

## 文档类型

### API 文档
- OpenAPI/Swagger 规范
- 接口说明和示例

### 架构文档
- 系统架构图
- 技术选型说明（含 oekit/oagentkit 分层）
- 数据库设计

### 部署文档
- 环境要求
- 部署步骤
- 配置说明（env 优先）

### 开发指南
- 本地开发环境搭建
- 代码规范（对齐 oekit AGENTS 硬规则）
- Git 工作流

## 工具推荐

- Swagger UI - API 文档展示
- Draw.io - 架构图绘制
- MkDocs - 文档站点生成
