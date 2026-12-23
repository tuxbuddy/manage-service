# TuxBuddy Manage SDK

## v0.1.0

适用于 Manage Service v0.6.0，Go 1.26 起。

- 新增独立 Go 模块。服务间使用 Kitex 和 NNS，外部调用使用 HTTPS。两种客户端共用数据模型、上下文超时和错误分类。
- 单项目 `agents:observe` 凭据可一次检查 1 至 100 台主机，返回有时效的逐台结论。支持绑定集群、Agent UUID 和 CPU 架构。
- 提供 Fuxi v1 清单读取、资产分页、仓库发布与任务查询、命令记录等待。`unknown` 会停止等待，SDK 不下发或重放命令。
- HTTPS 客户端和命令行支持显式指定私有 CA 证书包，保留主机名和有效期校验。
- 提供 `tuxbuddy-preflight` 命令行。退出码 0 表示主机预检通过，2 表示目标受阻，1 表示参数、凭据或服务出错。主机预检不能替代镜像摘要、实际部署回执和 Kubernetes 健康检查。
