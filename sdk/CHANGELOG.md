# TuxBuddy Manage SDK

## v0.2.1

- 适配 OeKit Kitex v0.18 的 import 路径调整（`nns/kitex` → `nns`），并升级依赖到最新版本。API 与协议不变。

## v0.2.0

与 Manage Service v0.8.0 联调，保留 Go 1.26 和快照 schema 1。先升级服务端，再签发项目密钥。

- 新增独立的项目权限 `agents:read`、`repositories:read` 和 `commands:status`。HTTP 与 Kitex 同时校验项目和操作。旧的全局凭据要单独迁移。
- 新增 `sdk/inventory`。Ark、AI Agent 可保留自己的网络策略与身份验证，复用项目和集群筛选、页长上限、清单完整性校验、主机详情与项目目录。
- Fuxi 支持主机 UUID、集群和架构校验。可从执行器保护的清单固定目标，冲突即停止。CLI 与 Go 接口共用脱敏报告。
- `PreflightBatch` 和 `-fuxi ... -batch` 按项目拆分，每次最多 100 台，整单最多 10,000 台。任何一批出错、受阻或过期都不放行。
- `ProjectKeyDir` 每次请求重读挂载密钥。`rpc.ProjectPool` 共享连接并限制并发，`rpc.KubernetesDNS` 可接入现有 NNS。关闭连接时等待进行中的调用完成。
- 原单项目接口和默认 CLI 退出码保持不变。命令状态只读，未新增命令下发或部署接口。

## v0.1.0

适用于 Manage Service v0.6.0，Go 1.26 起。

- 新增独立 Go 模块。服务间使用 Kitex 和 NNS，外部调用使用 HTTPS。两种客户端共用数据模型、上下文超时和错误分类。
- 单项目 `agents:observe` 凭据可一次检查 1 至 100 台主机，返回有时效的逐台结论。支持绑定集群、Agent UUID 和 CPU 架构。
- 提供 Fuxi v1 清单读取、资产分页、仓库发布与任务查询、命令记录等待。`unknown` 会停止等待，SDK 不下发或重放命令。
- HTTPS 客户端和命令行支持显式指定私有 CA 证书包，保留主机名和有效期校验。
- 提供 `tuxbuddy-preflight` 命令行。退出码 0 表示主机预检通过，2 表示目标受阻，1 表示参数、凭据或服务出错。主机预检不能替代镜像摘要、实际部署回执和 Kubernetes 健康检查。
