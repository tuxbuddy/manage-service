# C06 · 从样例到可见记录

[原单 #153](https://github.com/tuxbuddy/manage-service/issues/153) · [样例 #9](https://github.com/tuxbuddy/manage-plugins/issues/9) · [宿主 #138](https://github.com/tuxbuddy/manage-agent/issues/138) · [浏览器 #39](https://github.com/tuxbuddy/manage-frontend/issues/39) · [部署 #52](https://github.com/tuxbuddy/deploy/issues/52) · [组织 #35](https://github.com/tuxbuddy/TuxBuddy/issues/35)

**边界**　正式事件摄入未开启。没有新增表、API、运行配置、类型白名单或常驻任务。这里使用测试进程内的样例台账和隔离的 SQLite 告警、项目、节点、审计仓库。测试接入原有 `IngestExternal` 和 `GetAlert`，使用假通知端口，不发对外消息。

## 可复验的两条路径

1. [原生解码测试](../../plugindata/security_review_test.go) 复用 [插件样例](https://github.com/tuxbuddy/manage-plugins/blob/b658f60d116a057f1a1c890b5c0919df815367d0/security-sensor/testdata/c06/samples.json) 与[宿主编码器](https://github.com/tuxbuddy/manage-agent/blob/2f20a1d5f0c50f0c181cf167a7e024a999da3ca5/internal/httpreport/security_sensor_test.go)生成的 [12 个 zlib 帧](frames.json)。逐项核对来源、版本、46、节点信封、时间和原事件。12 个帧都能解包，现有 `DecodeTyped` 12 次均明确不支持 46。完整样本包含正常插件会丢弃的 3 个反例，用于独立测试接收边界。
2. [台账测试](../../alert/security_review_test.go) 直接向测试台账交付同一批样例，使用既有告警服务核验可查性。测试台按已登记节点确定项目。样例编号由测试信封提供，未写入 v1。事件正文、节点和编号相同视为重试，到达时间允许不同。同号异文、跨节点声明、格式、时间或严重度错误均拒绝。按原发生时间排序，保留到达时刻。S104 晚到 60 秒，仍排在原窗口。

| 台账 | 告警 | 入账 | 重复 | 无效或关闭 | 现有服务建告警 | 全量重投后新增告警 |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 关 | 任意 | 0 | 0 | 关闭 12 | 0 | 0 |
| 开 | 关 | 5 | 2 | 无效 5 | 0 | 0 |
| 开 | 开 | 5 | 2 | 无效 5 | 3 | 0 |

仅 S101、S104 和 S105 进入测试内呼。原始 `high` 在现有外部告警归一化后为 `warning`，`critical` 保持不变。[浏览器输入](visible.json) 同时保留原级别与现有告警级别，告警引用使用合成指纹。正式分级须明确再上线。未登记真实的安全事件语义动作，未触发自动诊断。

## 可见性、审计和退出

- ops 只见 S103、S102、S101、S104 和 node-d 的 C 档缺引擎提示。S101 与 S104 可往返告警。S105 及告警属于另一个项目。项目移交、撤权、缺失均不返回详情。停用后退出详情，丢弃待取响应。原告警查询按原有权限继续。
- 启用时逐批重放共 24 次写尝试，加 10 次读取。通过现有审计服务核对 34 条样例记录，含 5 次读取拒绝。关闭时 24 次写拒绝与 1 次读取拒绝均可追查。按请求号记录操作、结果和允许记录的合成编号，拒绝不留目标编号。告警原有审计另计。
- 结束测试即关闭临时库。跨进程去重与失败补偿、告警级别、真实节点身份、事件编号、保留期、审计语义登记、正式路由与真机联调仍待完成。未登记新配置键。

仓库根复跑。仅在重审裁剪结果后使用测试参数 `-args -c06.projection` 重建可见样本。

```sh
go test -count=1 -v -run '^TestC06' ./internal/app/alert ./internal/app/plugindata
go test -race -count=1 -run '^Test(C06|IngestExternal)' ./internal/app/alert ./internal/app/plugindata
```
