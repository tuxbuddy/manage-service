# B01　千节点持续负载与单副本对账

[manage-service#118](https://github.com/tuxbuddy/manage-service/issues/118) · [年度门槛 1、3、7](https://github.com/tuxbuddy/TuxBuddy/issues/36) · [原 SQLite 短测](../../PERF_1000.md) · 2026-12-28 UTC

**错峰稳态两档均通过所测条件。集中突发两档都超出 500 ms。** 每档 1,000 个独立身份，每 60 秒一次心跳。稳态 30 分钟内，MySQL 最慢接口 P99 为 13.94 ms，PostgreSQL 为 32.57 ms，都是任务创建。所有窗口的 HTTP 错误、业务错误、超时和 429 均为 0。两档均有完整模拟回执和创建审计。此次没有模拟 leader 切换、生产网络、真实主机执行或外部告警投递，不能据此判定高可用或批准发布。

## 复现实验

[MySQL 作业](https://github.com/tuxbuddy/manage-service/actions/runs/52218760042/job/161479469686) · [PostgreSQL 作业](https://github.com/tuxbuddy/manage-service/actions/runs/52218760042/job/161479469722) · [测量代码](https://github.com/tuxbuddy/manage-service/tree/e70771b317dfc8f1bd0281702f57388391d653f3/cmd/perf1000) · [A10 候选](https://github.com/tuxbuddy/deploy/blob/58896d547b145e16489c1433e360a6ddfc3dc32e/releases/candidate.json)

- 每档独立 Linux arm64、Ubuntu 24.04、内核 7.0.0-1020-azure、4 vCPU、约 15.6 GiB。负载与服务同机，通过独立内部 Docker 网桥直连，无对外端口。容器上限分别为负载 2 核 768 MiB、服务 2 核 1,280 MiB、数据库 2 核 1,280 MiB、Redis 1 核 256 MiB。共享物理资源，均未独占核。Go 1.27.5、Docker 28.0.4、Compose 2.38.2。
- 服务为原版 [v0.9.0 linux-arm64](https://github.com/tuxbuddy/manage-service/releases/tag/v0.9.0)（SHA-256 `2136bd0f5760d6e714a3832e940eff9075fc9f8621ac64d2f0d70d83a94f0018`），沿用 A10 的配置模板和 Alpine 3.25.1 文件系统。拉取使用可访问的 arm64 OCI 清单，和 A10 本地归档的清单摘要不同。已核对相同的配置 `d465dffe275a416c4cf6fbd2dc0470791424c2b58d101f4b18df22d125314521` 与层 `a41bd753a09b7ed72d1914aefb9f61000832301f2027d58baee9489242c1d0cb`。数据库切换为空库 MySQL 8.0.46 或 PostgreSQL 16.16，均配 Redis 7.4.12，关闭 AI。模板、镜像、压测程序摘要与实参见 [MySQL](mysql/inputs.json) 和 [PostgreSQL](postgres/inputs.json)。
- 只允许空节点清单。12 个装配协程逐个获取一次性注册令牌，用注册返回的节点 ID 和独立令牌，核对唯一性并分配到新项目。每 60 秒心跳后拉取任务，每 15 秒上报指标，每 30 秒上报一条合成遥测。16 个控制台协程各按 50 ms 轮换四类查询。每 2 秒创建一次只读 `config_fetch`，随机选 10 个不同节点。仅本轮模拟节点按本轮标记回执，无文件访问、重启及其他实际主机操作。
- 时间顺序为预热 120 秒、错峰 1,800 秒、终端关闭 120 秒、空闲轮询 120 秒、恢复 120 秒、同时突发 60 秒、排空 120 秒。恢复和排空只保留心跳、拉取和回执。错峰时同类请求均匀分布，突发时全部节点从第 0 秒开始。慢请求跳过过期调度，QPS 按包含尾部等待的实际时间计算，不能用理论速率替代。

在仓库根目录执行下列命令。需原生 Linux arm64、Docker Compose、Go 1.27.5、Python 3.11+、curl 和空输出目录名。短档用 12 节点、12 秒稳态验证装配，不能计入容量结论。临时凭据只在隔离环境内使用，脚本结束清除该次容器和卷。

```sh
bash scripts/e2e/capacity.sh mysql /tmp/b01-smoke --smoke
bash scripts/e2e/capacity.sh mysql /tmp/b01-mysql
bash scripts/e2e/capacity.sh postgres /tmp/b01-postgres
python3 -B scripts/e2e/capacity_report.py /tmp/b01-mysql
python3 -B scripts/e2e/capacity_report.py /tmp/b01-postgres
```

仅复核仓库存档时可以离线执行下列命令。汇总命令退出码只反映指定稳态、档位和全程对账，其他阶段须逐项看 `phases.*.checks`。缺少成功样本不计算分位数，失败不进入成功延迟的分母。回归用例还覆盖漏报被重复数抵消、串节点、旧尝试、审计不匹配及恰好 500 ms。

```sh
python3 -B scripts/e2e/test_capacity_report.py
python3 -B scripts/e2e/capacity_report.py docs/reports/b01/mysql
python3 -B scripts/e2e/capacity_report.py docs/reports/b01/postgres
go test ./cmd/perf1000
```

## 七个阶段

P99 列是各有样本接口中最高的成功请求 P99，不能当成总体 P99。RSS 只测服务进程。心跳列为窗口结束时列表中最老的持久化记录距当时的秒数。每档在每个窗口末都读到 1,000 台，均无 ≥180 秒的记录。

| 数据库 | 阶段 | 请求数 | 成功 QPS | 最慢接口 | P99 ms | 峰值 RSS MiB | 心跳最大秒 |
| --- | --- | ---: | ---: | --- | ---: | ---: | ---: |
| MySQL | warmup | 54,912 | 457.60 | dispatch/create | 43.08 | 75.84 | 120 |
| MySQL | steady | 825,899 | 458.83 | dispatch/create | 13.94 | 81.37 | 120 |
| MySQL | terminal-off | 55,061 | 458.84 | dispatch/create | 29.57 | 77.60 | 120 |
| MySQL | idle-terminal | 115,059 | 958.82 | dispatch/create | 39.62 | 81.77 | 120 |
| MySQL | recovery | 4,148 | 34.57 | ingest/heartbeat | 4.67 | 81.09 | 120 |
| MySQL | burst | 26,171 | 436.18 | ingest/telemetry | 1746.63 | 179.78 | 147 |
| MySQL | drain | 4,290 | 35.75 | dispatch/result | 2.48 | 162.19 | 118 |
| PostgreSQL | warmup | 54,907 | 457.56 | asset/inventory | 31.50 | 81.11 | 120 |
| PostgreSQL | steady | 825,875 | 458.82 | dispatch/create | 32.57 | 84.84 | 120 |
| PostgreSQL | terminal-off | 55,061 | 458.84 | asset/inventory | 31.30 | 82.92 | 120 |
| PostgreSQL | idle-terminal | 113,664 | 947.19 | dispatch/create | 259.53 | 88.09 | 120 |
| PostgreSQL | recovery | 4,148 | 34.57 | dispatch/result | 2.11 | 87.53 | 120 |
| PostgreSQL | burst | 25,913 | 431.88 | dispatch/create | 1771.83 | 190.80 | 129 |
| PostgreSQL | drain | 4,300 | 35.83 | dispatch/result | 1.71 | 172.68 | 120 |

- **空闲终端**　无会话，按每节点 2 秒一次轮询，两档各增 60,000 次请求。MySQL 轮询 P99 9.09 ms，PostgreSQL 48.50 ms。PostgreSQL 任务创建 P99 从 28.35 ms 升至 259.53 ms，仍低于门槛。每档一次顺序对照，没有消除缓存、定时调度和执行顺序的影响。
- **集中突发超标**　两档的心跳、指标、遥测、拉取和创建均超过 500 ms。MySQL 仅 10 条回执在突发窗口内完成，剩余 290 条随后完成。PostgreSQL 的 300 条全部在排空期完成，突发窗口回执延迟缺样。最坏窗口的服务 RSS 达 179.78 / 190.80 MiB，排空末仍有 147.38 / 117.42 MiB。暂不能断言完全回落或存在泄漏。
- **整改与复验**　服务端接入和任务模块先保留本次结果，分别测数据库等待、请求排队和分配峰值。Agent 单独复测分散首轮上报与恢复后限速。再以相同模拟器、独立负载机、相同镜像重跑两库同相突发与更长恢复，分别核对超时、回执和 RSS 回落。空闲终端另以随机交叉顺序复跑。未经复验不扩大同步重连规模。继续沿 #118 跟踪。

## 稳态成功请求分位数

按成功请求的最近秩计算，时间单位 ms。下表各行均有成功样本，错误率、超时和 429 都为 0。每档的 900 次创建对应 9,000 个目标，稳态内返回的 8,999 条回执包含跨窗口到达的任务，须按全程标识对账。

| 数据库 | 接口 | 请求数 | 成功 QPS | P50 | P95 | P99 | 最大 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| MySQL | ingest/heartbeat | 30,000 | 16.67 | 1.53 | 5.43 | 7.33 | 229.58 |
| MySQL | ingest/metrics | 120,000 | 66.67 | 2.42 | 7.50 | 10.33 | 363.33 |
| MySQL | ingest/telemetry | 60,000 | 33.33 | 3.72 | 10.23 | 12.75 | 495.29 |
| MySQL | dispatch/pull | 30,000 | 16.67 | 0.67 | 3.39 | 5.46 | 126.72 |
| MySQL | dispatch/create | 900 | 0.50 | 7.92 | 11.50 | 13.94 | 133.41 |
| MySQL | dispatch/result | 8,999 | 5.00 | 1.93 | 3.06 | 4.56 | 130.54 |
| MySQL | query/instances | 144,000 | 80.00 | 4.49 | 7.26 | 9.35 | 17.08 |
| MySQL | query/overview | 144,000 | 80.00 | 7.28 | 9.51 | 11.21 | 22.46 |
| MySQL | asset/inventory | 144,000 | 80.00 | 6.13 | 8.88 | 11.02 | 22.81 |
| MySQL | asset/packages | 144,000 | 80.00 | 2.12 | 3.34 | 4.32 | 11.05 |
| PostgreSQL | ingest/heartbeat | 30,000 | 16.67 | 1.36 | 15.93 | 20.70 | 169.80 |
| PostgreSQL | ingest/metrics | 120,000 | 66.67 | 2.21 | 11.89 | 22.46 | 189.84 |
| PostgreSQL | ingest/telemetry | 60,000 | 33.33 | 3.55 | 19.88 | 25.85 | 208.16 |
| PostgreSQL | dispatch/pull | 30,000 | 16.67 | 1.47 | 7.02 | 16.12 | 99.61 |
| PostgreSQL | dispatch/create | 900 | 0.50 | 17.64 | 28.37 | 32.57 | 83.32 |
| PostgreSQL | dispatch/result | 8,999 | 5.00 | 1.71 | 6.88 | 10.29 | 102.37 |
| PostgreSQL | query/instances | 144,000 | 80.00 | 7.06 | 19.54 | 22.92 | 63.85 |
| PostgreSQL | query/overview | 143,999 | 80.00 | 8.90 | 21.02 | 24.82 | 67.96 |
| PostgreSQL | asset/inventory | 143,989 | 79.99 | 13.29 | 26.94 | 30.84 | 79.67 |
| PostgreSQL | asset/packages | 143,988 | 79.99 | 2.25 | 15.79 | 19.42 | 66.33 |

每档稳态 361 次采样，含首尾，采样失败 0。审计队列采样峰值 0、丢弃增量 0，遥测接收增量 60,000、过期 0、重复 0。Redis 拒连和淘汰 0。心跳年龄 P50 / P99 / 最大分别为 90 / 119 / 120 秒，符合[服务端持久化节流](https://github.com/tuxbuddy/manage-service/blob/2ba74293b723f689224e5a9be7e9fbae681aee4d/internal/app/agent/service.go#L487)下的观测。5 秒采样不能排除采样之间的瞬时排队。未接入外部告警接收器，不能证明告警投递链路。

## 逐任务与审计

两档各有 **1,110 个创建请求、1,110 条成功创建审计、11,100 个任务目标、11,100 个成功模拟回执**。总请求分别为 1,085,540 和 1,083,868。每档共接收 74,000 条合成遥测，重复、过期和审计丢弃均为 0。每次请求的全部目标均已领取并完成，无错误尝试、漏项、多余、拒绝或重复回执。未验证真实命令副作用、回执的独立审计、主副本切换或节点卷故障。

1. 从 `report.json.gz` 的 `tasks.created` 取请求 ID、创建阶段、任务、尝试和 10 台节点。与 `audit.tsv.gz` 中审计 ID、请求 ID、HTTP 状态、动作、调用者类型逐个核对，要求各有一条 200 的 `ops.create / user`。
2. `tasks.tsv.gz` 从空库的全部任务左连接全部目标，按任务 ID、任务尝试、任务状态、目标 ID、节点 ID、目标尝试、目标状态、已领取、已完成排列。多重集合匹配后再用目标 ID 对齐 `tasks.receipts`。两端均核对重复和缺失。SQL 见[采集脚本](../../../scripts/e2e/capacity.py)。
3. [MySQL 对账](mysql/summary.json) · [PostgreSQL 对账](postgres/summary.json) · [解压后 SHA-256](SHA256SUMS.raw)。每个目录的 `index.txt` 记录运行号、临时制品号和原 ZIP 摘要。存档已剔除运行环境的凭据和日志，三份 gzip 解压后与原文件逐字节一致。
4. 各档 [MySQL 接口明细](mysql/endpoints.csv)、[PostgreSQL 接口明细](postgres/endpoints.csv) 包含成功分位、超时、错误率和 429。[MySQL 10 秒曲线](mysql/latency.csv) · [PostgreSQL 10 秒曲线](postgres/latency.csv) · [MySQL 5 秒资源采样](mysql/samples.csv) · [PostgreSQL 5 秒资源采样](postgres/samples.csv)。每桶分接口的请求量与 P99 见原报告 `windows[].curve`。

C01 仍需三副本、负载均衡和受控停主实验，C09 门槛 1、3、7 仅引用本次单副本证据。
