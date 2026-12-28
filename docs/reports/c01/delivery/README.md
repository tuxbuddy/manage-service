# C01 · 创建、领取、回执中断后的对账

**两种数据库都能凭原回执确认成功，领取响应丢失的任务在最后一次对账时仍为 unknown。** 两种情况下重试都被拒绝，防止同一动作在结果不明时再次执行。三副本接管本身不能判定节点做了什么。

| 独立试验 | 时间线与汇总 | 原始记录 |
| --- | --- | --- |
| [MySQL 8.0.46](https://github.com/tuxbuddy/manage-service/actions/runs/52312444363/job/161786154499) | [逐步记录](mysql/controls.csv) · [复算](mysql/summary.json) · [清单](mysql/index.json) | [请求](mysql/requests.tsv) · [目标](mysql/tasks.tsv) · [模拟执行](mysql/effects.tsv) · [审计](mysql/audit.tsv) |
| [PostgreSQL 16.16](https://github.com/tuxbuddy/manage-service/actions/runs/52312444363/job/161786154329) | [逐步记录](postgres/controls.csv) · [复算](postgres/summary.json) · [清单](postgres/index.json) | [请求](postgres/requests.tsv) · [目标](postgres/tasks.tsv) · [模拟执行](postgres/effects.tsv) · [审计](postgres/audit.tsv) |

## 试验选择

[千节点复测](../observed/README.md)在突发后排空 120 秒，无法区分尚未超时、没有执行和已经执行但结果未送达。这里另起新库，用同一份 Linux ARM64 v0.9.0 服务二进制、三个进程、Redis 和 HTTP 入口，跨过[默认超时 600 秒及宽限 60 秒](https://github.com/tuxbuddy/manage-service/blob/2ba74293b723f689224e5a9be7e9fbae681aee4d/internal/app/ops/service.go#L32-L34)。[回收器](https://github.com/tuxbuddy/manage-service/blob/2ba74293b723f689224e5a9be7e9fbae681aee4d/internal/app/ops/service.go#L842-L845)定期检查，首次读到 unknown 可以晚于 660 秒。

每档只注册 12 个模拟身份，取三个不同节点，各建一个无主机副作用的 `config_fetch`，尝试号均为 1。记录 `(任务、尝试、Agent、目标)`，用测试载荷中唯一的请求名对照数据库和审计。三次故障都由[专用客户端](https://github.com/tuxbuddy/manage-service/blob/9239eb42e881da683ca2ea0eef65f73027ab88f5/scripts/e2e/c01/driver/delivery.go)注入，未修改服务状态机或系统时间。

| 故障 | 注入位置 | 两档独立模拟执行次数（每档） | 最后一次观测 |
| --- | --- | ---: | --- |
| 任务 1 创建响应丢失 | 创建已返回 HTTP 200，拦在调用方解码前 | 1 | 创建端未取得编号。领取端拿到带请求标识的载荷，回执并对账成功 |
| 任务 2 领取响应丢失 | 服务已记录领取，HTTP 200 未传给处理逻辑 | 0 | 服务标为 sent，节点未见载荷。超时后重试 409，前后两次对账仍为 unknown |
| 任务 3 执行结果未发送 | 节点已模拟执行，发送回执前截断请求 | 1 | 超时后重试 409，首次对账仍为 unknown。只发送原回执，再次对账为 success |

任务 1 在停主前已完成。任务 2、3 在停主前分别确认 pending/sent，再从 SQL 快照确认两个目标均为 sent。向调度租约持有者 r1 发送 SIGKILL，退出码为 137。两组调度租约都由 r2 接手，代次从 1 到 2。120 秒后两个目标仍为 sent。约 650 秒开始每 3 秒各查一次，共 21 对观测。

| 相对停主命令开始（秒） | MySQL | PostgreSQL |
| --- | ---: | ---: |
| 调度租约接管区间 | 77.927–79.252 | 73.680–74.965 |
| 任务 2 最后一次 sent 至首次 unknown | 707.518–710.524 | 707.408–710.412 |
| 任务 3 最后一次 sent 至首次 unknown | 707.520–710.527 | 707.408–710.414 |
| 最末一次对账读数 | 710.554 | 710.423 |

租约上下界按[首轮方法](../README.md)计算。状态区间记录客户端拿到两次查询结果的时刻，无法精确定位服务内部写入时间。MySQL 的两项重试审计 ID 是 42、45，PostgreSQL 是 42、43。主动对账审计有请求名和状态码，但语义动作列为空，不能单靠该列还原操作。异步审计的编号顺序不能代替客户端时间线。

## 发布判断

- 两个失联目标在服务侧都有记录。按[任务状态约定](https://github.com/tuxbuddy/manage-service/blob/2ba74293b723f689224e5a9be7e9fbae681aee4d/docs/TASK_DOMAIN.md#L34-L42)，没有节点证据应保留 unknown。实验端通过日志知道任务 2 没执行，服务无法得到这个事实。该目标在观察结束时未满足发布门槛 07 所需的确定结论。后续不能用重发命令、删除记录或猜测失败来消除未决状态。
- 实验中任务 1 的 HTTP 200 与千节点 MySQL 突发时的 HTTP 500 有别，任务 3 的截断点也早于收到拒绝响应。结果只验证这些路径的行为，无法追认原任务 1097 或 1083 的状态。未测真实命令执行器、网络重连、持久化发件箱和探针残留。
- 下一步应让客户端以尝试号、目标和执行凭据持久化领取与回执。优先补传已有结果。没有可信结论时按原任务继续查证，保留审计。再次试验要区分只补发回执和重新执行。

## 复核与复跑

在服务仓库根目录，可直接离线校验两份原始记录和已知反例。校验成功表示复现了两成功、一未决的控制结果。`summary.json` 中 `reconciled` 仍为 false。

```sh
python3 -B scripts/e2e/c01/delivery_review.py
python3 -B -m unittest discover -s scripts/e2e/c01
```

独立复跑使用[首轮隔离条件](../README.md)及[实测工作流](https://github.com/tuxbuddy/manage-service/blob/9239eb42e881da683ca2ea0eef65f73027ab88f5/.github/workflows/ci.yml)。每档在一台临时 Linux ARM64 环境运行，先取回 B01 固定提交。第二档将两处 `mysql` 换为 `postgres`。小规模配置中的 `smoke=true` 只借用注册参数，驱动直接进入失联对照，跳过容量窗口。

```sh
work="$(mktemp -d)"
git worktree add --detach "$work/b01" 6ad229212d2270e9b99f62558748c9a9c1132b70
C01_DISPOSABLE=yes C01_DELIVERY=yes bash scripts/e2e/c01/run.sh mysql "$work/b01" "$work/output"
python3 -B scripts/e2e/c01/delivery_review.py --trial "$work/output/delivery" --db mysql
git worktree remove "$work/b01"
```

`controls.csv` 按微秒记录事件，`requests.tsv` 只留三条合成载荷，`inflight.tsv` 是停主前的查询。`effects.tsv` 按执行点独立追加。归档不含令牌、凭据或私有载荷。对应 [#118](https://github.com/tuxbuddy/manage-service/issues/118) 和 [C09](https://github.com/tuxbuddy/TuxBuddy/issues/36)。
