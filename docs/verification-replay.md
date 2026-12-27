# 告警、诊断与处置后复测对账

[任务 #159](https://github.com/tuxbuddy/manage-service/issues/159) · [配套演练](https://github.com/tuxbuddy/deploy/pull/60) · [逐点记录](verification-replay-2026-12-27.json) · 2026-12-27 UTC

**验收判断**　4 条告警、4 个复测任务、5 次尝试。已改善 1 次，未改善 2 次，证据不足 2 次。详单中的样本数、均值、判定、证据编号与页面、HTTP 详情及 SQLite 原始数据核对一致。人工关闭未记为恢复。重复低值样本能让原算法误判，已在本次源码修正，候选版本仍需重新出包、重跑。

## 环境与判定

本地隔离的 Linux arm64 单机，SQLite，服务端 0.9.0、控制台 0.7.0，[A02 候选输入](https://github.com/tuxbuddy/deploy/blob/e4bae0b/releases/candidate.json)。使用无 AI 的合成回放，故障 `cgroup-cpu-throttling`。仅对本轮实例开启 `ALERT_AUTO_RESOLVE=true`、`ALERT_EVAL_INTERVAL_SEC=15`，未改动默认配置。告警针对 `cpu.cgroup_throttled_ratio` 高于 20%，持续 60 秒。复测取同一对象的算术均值，下降至少 20% 才算改善，窗口左闭右开。无样本时禁止把均值占位的零当作实际测量。

演练项目 1、规则 1。节点 1 的手工诊断 #1、尝试 1、模板 `sched_offcpu`，16:45:44 返回 succeeded 并确认卸载。它只说明回放任务已完成。规则未启用自动诊断，四条复测使用 `alert:<编号>` 绑定原告警，手工诊断按项目、节点与不可变资源标识单列。原脚本使用自由文本并把同一诊断编号传给多个节点，告警详情也无法据此找回验证任务，故该轮只用于定位问题。

## 预期与实际

节点 UUID、精确的纳秒窗口、每一个 UTC 采样时间、值及证据编号均见[逐点记录](verification-replay-2026-12-27.json)。表内时间取至秒，括号内为样本数。

| 组别 | 节点 / 告警 / 验证 / 尝试 | 基线 → 后窗 | API 与页面，预期均命中 |
| --- | --- | --- | --- |
| A 撤除限制 | 1 / 1 / 3 / 1 | 45 (7) → 0 (12) | 下降 100%，succeeded，已改善。告警独立判为 observed |
| B 维持限流 | 2 / 2 / 1 / 1 | 45 (7) → 45 (12) | 变化 0%，failed，未改善。人工关闭后仍为 failed，状态 closed，原因为 manual，resolved_at 为空 |
| C 停报 | 3 / 3 / 2 / 1 | 45 (7) → 无 (0) | inconclusive，证据不足。告警维持 firing 和 no_data，保留最后采样时间 |
| D 回落后再次限流，回放中断 | 4 / 4 / 4 / 1 | 4.5 (10) → 无 (0) | inconclusive。服务端保留已观察到的告警恢复，页面不显示改善。保留此轮异常记录 |
| D 恢复上报并重试 | 4 / 4 / 4 / 2 | 45 (7) → 45 (12) | 变化 0%，failed，未改善。原任务进入 pending，尝试号加一，先清空旧证据，再采新基线。未创建新任务 |

A、B、C 的基线为 16:43:56–16:45:56，实收 16:44:47–16:45:54。间隔 60 秒，后窗 16:46:56–16:48:56，A、B 实收 16:46:57–16:48:55。D 首次后窗中回放进程已退出，不能用该次缺测替代“仍在限流”的反例。第 2 次基线 16:54:56–16:56:56，后窗 16:57:56–16:59:56，实收 16:57:57–16:59:50。再次执行完整验证，任务数仍为 4，详情逐个返回正确的验证编号。

## 源码回归

使用真实 SQLite 仓库与可控时钟，按同一节点、资源 UUID、容器 ID 和指标固定对象。每个场景独立建库，不改动发行包。

| 场景 | 判据与结果 |
| --- | --- |
| 重复、乱序标签 | 基线 60，后窗 60 和 45。45 共到达 5 次时旧算法得到 47.5，误判 20.83% 改善。按时间、全量标签和值去重后均值 52.5，仅下降 12.5%，判 failed。时间不同、其他标签不同或实测值不同仍计入 |
| 晚到 | 采基线后补入旧点不改变已保存基线，判定结束后补后窗点也不改终态证据 |
| 同名重建和转部门 | 同名新容器不能补原窗口。主机转部门并离开原项目，后窗为 0 条，均判证据不足。只修改部门文本且项目和 UUID 未变时仍按原对象采样。部门字段自身不授予项目权限 |
| 撤权、重试 | 成员撤权后按 ID 读取和重试均被拒绝，跨项目列表返回 0 条。授权成员重试后不继承上次证据，旧尝试不能覆盖新尝试 |
| 手工诊断引用 | 项目、节点或资源 UUID 不同及标识为空均拒绝。自由文本工单也必须引用同一对象的真实诊断。没有相关诊断时省略 diagnosis_task_id |

## 复跑与清理

1. 仅在一次性面板使用演示项目。准备独立数据卷、回环端口和临时管理员凭据。按[演练说明](https://github.com/tuxbuddy/deploy/blob/3cbe3d7/website/docs/user-guide/first-diagnosis.md)在同一终端设置 FIRST_DIAG_SERVER、FIRST_DIAG_STATE_DIR、FIRST_DIAG_ADMIN_TOKEN，令牌只从私有凭据源注入。固定状态目录并保持回放进程存活。
2. 在 deploy 仓库运行 `bash scripts/e2e/first-diagnosis.sh up`、`bash scripts/e2e/first-diagnosis.sh verify`。在控制台打开演练项目的告警详情，逐条对照 GET /api/v1/alerts/{id} 和 GET /api/v1/verification-tasks/{id}。核对选择器、阈值、尝试、证据编号和前后窗。先保存异常证据再重试同一任务。复跑确认任务数不变。
3. 验证结束后对仍在告警的 B 执行人工关闭并填写原因。重新读取原任务和告警，确认无恢复时间、判定未被重写。在停写后的 SQLite 副本上执行完整性检查。按 agent_id、metric 和半开时间范围对 metric_samples 独立重算，核对 verification_tasks、alert_instances 和 diagnosis_tasks 的项目与资源。仅提交脱敏数值，勿上传状态目录或数据库。
4. 在本仓执行 `go test -count=1 ./internal/app/verify ./internal/app/alert ./internal/app/metric`。观测到的重复误判须作为失败用例长期保留。用同一状态目录和服务地址执行 `bash scripts/e2e/first-diagnosis.sh down`。本轮已删除演示节点和项目。销毁私有数据副本与演练卷。

供 [A09 试用](https://github.com/tuxbuddy/TuxBuddy/issues/36) 和 [A10 升级复查](https://github.com/tuxbuddy/deploy/issues/57) 使用。受控样例未再出现误报恢复或撤权后返回。未覆盖 ClickHouse 实例、真实内核故障、生产网络、连续跨项目迁移与长时间压测，不能据此做可用性承诺。
