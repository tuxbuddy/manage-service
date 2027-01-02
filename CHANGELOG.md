# Changelog

> 本文件由 `scripts/gen-changelog.sh` 从 git tag + 提交信息自动生成，请勿手工编辑。
> 发版流程见 docs/RELEASE.md：`--new vX.Y.Z` 生成待发版段 → 提交 → 立刻打 tag。

## [v0.13.0] - 2027-01-02

### 新增

- add versioned jobs, controlled patch plans and evidence-based remediation (d130341)
- 适配 oekit/kitex v0.18 并升级依赖到最新 (9740aa9)

### 修复

- align Kitex transport with the current SDK contract (816a70f)

## [v0.12.2] - 2027-01-01

### 修复

- reclaim stale k8s resource ownership on agent re-registration (0d68c9c)

## [v0.12.1] - 2027-01-01

### 修复

- satisfy errcheck and keep historical c01 evidence verifiable (13d1ccb)

## [v0.12.0] - 2027-01-01

### 新增

- unify service ops API and add S3 blob storage (70190fa)

## [v0.11.0] - 2027-01-01

### 新增

- Nacos 首读整份应用启动配置并升级 oekit 至 BOM v0.18.15 (cebb228)

### 修复

- Nacos 首读合并后的 Validate 覆盖 Load 全部结构校验 (bebbd90)

### 杂项

- oekit 追平各模块 latest 并升级 gorm mysql 驱动到 v1.6.1 (774c739)

### 其他

- Merge pull request #183 from tuxbuddy/feat/nacos-validate-structural-20270101 (0534859)
- Merge pull request #182 from tuxbuddy/chore/oekit-latest-modules-20270101 (b50ce3d)
- Merge pull request #181 from tuxbuddy/feat/oekit-latest-nacos-config-20270101 (7282c80)

## [v0.10.4] - 2026-12-31

### 文档

- 同步 peerfs 写穿复制 PUT 路由契约 (#180) (8adcdc2)

## [v0.10.3] - 2026-12-31

### 修复

- peerfs 写穿复制制品与分片，修复缩容后跨副本文件缺失 (#180) (50b1db9)

## [v0.10.2] - 2026-12-31

### 修复

- Walk 回调显式关闭文件句柄，避免大仓库遍历 fd 累积 (#165) (691e963)

## [v0.10.1] - 2026-12-31

### 新增

- 支持 Sentinel 故障转移模式（REDIS_SENTINEL_ADDRS / REDIS_MASTER_NAME） (ad461f1)

## [v0.10.0] - 2026-12-31

### 新增

- report project duty cohorts and version personal review decisions (dbf9e99)
- show detected row mismatch counters only to super admins (26bad0a)
- expose consistent heartbeat storage outcomes to super admins (8cf809e)
- resolve a unique visible address before fuzzy search pagination (da1ea75)
- show original targets and cross-page correlation hints in the duty queue (8787aa5)
- persist incident handoffs and scope delivery and verification by project (9d4cedc)
- OIDC 协议层接入 Zeus SDK v0.2.0 (a1ee531)
- 支持显式绑定已有账号到统一身份 (e85e01d)
- 多渠道告警通知与规则模板（webhook/邮件/钉钉/企微/飞书） (5642488)
- 新增 /api/v2/ai/* BFF 代理（cookie 会话转用户 JWT）并同步契约 (cc2235d)

### 修复

- 多副本 per-replica /data 跨副本按需读取与删除传播 (783a24f)
- check weekly cursor closure and plugin fixture writes (43f4c72)
- preserve original sample time when reconciling plugin uploads (dd9806a)
- reserve ClickHouse writes and reconcile ambiguous plugin confirmations (71acd9f)
- record confirmed plugin deliveries and prevent duplicate projections (8900523)
- apply retention eligibility on the transaction that deletes the batch (d1003e7)
- expire reviews atomically and flag incomplete weekly history (308d228)
- handle cleanup errors and keep telemetry checks lint-clean (1be7aac)
- commit complete telemetry rows or reject the batch and preserve the prior receipt (bd96a9e)
- publish heartbeat storage outcomes and assert the exported schema (2c7d1af)
- synchronize test limiter rotation with active HTTP workers (f73571c)
- keep newer observations on cached replies and scope unchanged timestamps to MySQL (340fbce)
- require a stored observation before throttling heartbeat retries (c3cd24c)
- keep service credentials separate from personal duty membership (52f98ae)
- enforce the queue deadline before dispatch and read only access fields (1c5118f)
- 服务账号合成主体 IsSuperAdmin 只认 admin scope（#177） (99c5ad8)
- signal only confirmed rule refusals with a scoped 503 (8e5ab88)
- retry SQLite rule creation only on confirmed non-commit (421036d)
- retry unacknowledged writes with immutable keys and report terminal gaps (1ce93a9)
- reconcile late task commits without replaying completed deliveries (729bffc)
- require explicit confirmation for all-project maintenance windows (ebcf0b5)
- commit subscriptions with state, page terminal tasks and surface scoped receipts (0f553b6)
- 使用公开 OIDC 库完成统一登录与退出 (a8eb89b)
- 让手工上传的 RPM 与 DEB 索引指向可读的发布包体 (tuxbuddy/deploy#28) (a29f6f7)
- 允许无特权容器读取临时目录中的公开模板 (e70771b)
- 按同配置同层的 Linux arm64 上游清单拉取基镜像 (d4dcc7f)
- keep restored MySQL history on one epoch timeline through purge (92ec513)
- stop dispatchers on lease loss and serialize shared SQLite memory writes (f1ebe72)
- signal transient credential store failures without invalidating agents (e0feb72)
- budget SQL connections per replica and export pool pressure (cc5ca68)
- publish related alerts on incident queue entries and verify the SDK contract (9763883)
- 排除重复采样和跨节点诊断，补齐五次复测对账（#159） (19d9ae1)
- resume evaluations at takeover and preserve per-target receipts and actors (b3be8e7)
- 原始样本清理的批量加本轮上限，消除慢快之间的振荡与重复告警（#152 后续） (5955289)
- resolve error schemas and validate SDK release contracts (6eaee69)
- 用户管理列表补齐统一身份绑定映射 (6eec86d)
- gate short raw retention on both closed rollup windows (1af722d)
- 生产环境 GORM 日志降为 Warn，sqlite 显式传连接池选项 (07454cd)
- 事件订阅/投递查无记录返回404 + 公开读白名单回归测试 (29f5e2d)

### 性能

- read each PostgreSQL weekly revision group once on fresh datasets (b366f98)
- return the stored PostgreSQL heartbeat and avoid cold snapshot reads (095752a)
- check access and pending work together on idle agent polls (237bd97)

### 文档

- define heartbeat acknowledgement and replica count semantics (3a04ca7)
- sync generated duty status schema for pull (4abe2a8)
- sync generated duty status schema for rollup (0be8e17)
- archive and independently reconcile MySQL and PostgreSQL B01 results (#118) (6ad2292)
- 说明统一身份显式绑定与同名冲突策略 (3257a77)
- 同步统一身份绑定契约 (4a6c367)

### 测试

- align retention cursors with the evaluation clock and check bucket boundaries (05a0981)
- combine the weekly review and local main in an isolated workspace (8311704)
- distinguish confirmed rollbacks from uncertain, external and partial writes (ccfcdbf)
- reproduce silent SQL omissions and acknowledged plugin truncation (59e9252)
- reproduce resetting rate limiters during concurrent SDK calls (6c94ac3)
- assert PostgreSQL heartbeat reads and stored result in a temporary table (42d947e)
- reproduce regressing acknowledgement on a warm replica (bcf4775)
- reproduce acknowledged no-op heartbeats and stale replies (9336539)
- configure SQLite in the duty access fixture (c025690)
- match administrator counters to active storage and cgroup guards (774501d)
- assemble fixed P1 and upstream revisions for local compatibility checks (95fb762)
- 适配 #177 超管合成语义——集成键改 admin scope (d0c27b4)
- reproduce late admissions and excess agent fields under load (b6fe854)
- require a distinct response for a known rule refusal (e0f2cb9)
- reproduce SQLite contention and ambiguous rule commits (6621c64)
- reproduce canceled records and refused writes sharing a request ID (c8cb413)
- account for archived batches when checking outer transaction rollback (f6c3b68)
- reproduce terminal tasks committed after a later successful scan (8bcd4ac)
- identify extracted service roots by Go module path (dac756c)
- wait for receiver acknowledgement before checking the exported log count (75dce87)
- count executed reads separately from nested query generation (3f840d3)
- count executed reads separately from nested query generation (231f045)
- freeze lockout time and surface failed storage updates (da157b1)
- reconcile C06 samples against native intake, audit and alert services (#153) (c21315f)
- preserve alert attempts and replay evidence review for C05 (#161) (466adc1)
- check event-time host ownership and access for C04 (#162) (45e566f)
- 拆分停主与突发对账并保留告警和失联反例 (#118) (a2b8a37)
- 区分创建响应、领取响应和执行回执未送达的三种结果 (#118) (9239eb4)
- 通过镜像 HTTP 处理器核验上传索引和包体 (tuxbuddy/deploy#28) (91a5c78)
- 对照存活副本均分、监测审计积压并验证隔离通知 (#118) (caa5b6c)
- 归档千节点停主序列、尝试对账和切换期失败 (#118) (dd844a1)
- 三副本经负载均衡停主并对账超时和迟到回执 (#118) (4f84074)
- 跨审批、任务与复测核对高危操作证据（#160） (67910eb)
- 按成功请求和逐任务回执复验千节点候选（#118） (a44e2e2)
- 覆盖资产摘要迁移、重新验权和超时降级（tuxbuddy/ark#5） (03062c4)

### CI

- 允许空缓存运行机按固定 go.sum 拉取模拟器 protobuf (#118) (2e4b105)

### 其他

- Merge pull request #179 from tuxbuddy/review/p1-duty-20261231 (fc70e05)
- Merge pull request #178 from tuxbuddy/merge/consolidate-20261231 (9ee88e3)
- Merge pull request #169 from tuxbuddy/test/b06-approval (0447c27)
- Merge pull request #168 from tuxbuddy/test/b01-capacity (5db5aa8)
- Coordinate metric rollups, order conflicting writes and expose local worker results (d32ce73)
- Integrate local main into the isolated P1 candidate for manage-service (6372099)
- Keep older batch receipts across restarts and compare saved verification windows (b9991ce)
- Mark heartbeat requests rejected before dispatch without retrying writes (4e66104)
- Identify reported latency percentiles in live and archived verification views (78091cd)
- Use one PostgreSQL commit for packet data and isolate latest-value failures (8800dba)
- Keep host receipt timestamps in latest readings and repair stale cache entries from retained samples (5def96e)
- Choose the newest in-window alert per open peer and batch shared queue lookups (06dcc82)
- Persist runtime changes inside the heartbeat throttle window (d774fe6)
- Merge pull request #175 from tuxbuddy/test/c06-ledger (96a18e8)
- Reject incomplete host metric batches before writing or confirming them (c7d5afc)
- Merge pull request #174 from tuxbuddy/test/c05-alert-advice (19301fa)
- Merge pull request #173 from tuxbuddy/test/c04-host-history (edd63b9)
- Reject invalid histogram filters before selecting storage and honor repeated labels (6216a90)
- Keep disjoint histogram counts across rollup intervals and flag mixed writers (50a8150)
- Expose typed handoff, delivery, coverage and verification contracts (5c96fec)
- Commit each histogram atomically and evaluate complete cumulative distributions (35adcb3)
- Merge pull request #170 from tuxbuddy/test/c01-replica-takeover (a554391)
- Merge main for the portable build and upload regression checks (6e48b98)
- Keep signed verification results directional and flag unsafe historical conclusions (57de48e)
- Merge pull request #171 from tuxbuddy/fix/phase-c-mirror-payload (860ffdb)
- Merge pull request #172 from tuxbuddy/fix/portable-oidc-rp (6411dfe)
- Publish metric receipt counts in the checked OpenAPI contract (c67cbdd)
- Bound bulk uploads, heartbeats and task pulls on shared SQL pools (d7ef6f6)
- Throttle heartbeats only after successful writes and reject older snapshots (bef5cab)
- Keep a bounded record of committed host metric uploads across replicas (dc9f286)
- Queue SQLite telemetry outside the connection pool and mark safe refusals (4285222)
- Accept the full bounded metrics backlog from released agents (97b8fbd)
- Preserve canceled SQLite telemetry writes when database/sql rolls back first (613c0dc)
- Reserve pod memory before decoded agent writes and report explicit backpressure (aed3553)
- Merge branch 'feat/zeus-sdk-v020' into main (e09a880)
- Merge branch 'feat/p1-incident-duty' into main (c643a10)
- Integrate current main into the incident-duty candidate (b79b033)
- Merge pull request #164 from tuxbuddy/test/a08-context-transitions (8ca33a8)
- Preserve both historical metric layers across cold upgrades, delayed workers and raw retention (2dd7b9e)
- Serialize status callbacks, retire superseded retries and scope business evidence to the alert target (ff045e3)
- Merge pull request #163 from tuxbuddy/test/a07-verification-evidence (59c2816)
- Merge pull request #158 from tuxbuddy/fix/openapi-errors-sdk020 (3ea3459)

### 其他

- include the approved B06 replay fixtures with the integrated candidate (c37cd76)
- keep B01 delivery counts and P1 audit snapshots in the same scrape (03074bc)
- retain both rollup guards and honor the explicit raw purge override (dac7161)
- 在 B01 合入后联合验证审批和容量回归 (dccf005)
- reconcile previously integrated branch history (bb92f6e)
- 同步当前主线以复验 B06 审批与回执 (d2332db)
- 保留 B01 双库复验和 C01 三副本切换的报告入口 (f080ece)

## [v0.9.0] - 2026-12-27

### 修复

- require fresh recovery evidence, scope verification and scan all rules (b8f2455)

### 测试

- synchronize the first retention tick and wait for shutdown (13bb453)

## [v0.8.2] - 2026-12-27

### 修复

- 原始样本清理让出写锁——占空比不超过一半、撞锁退避重试、错开整点、小批量起步（#152 后续） (786b120)
- rollup 过期清理按 (step_sec, bucket) 索引定位，去掉每分钟两次的全表扫描与写锁占用（#157） (8fa26c3)

## [v0.8.1] - 2026-12-27

### 修复

- 关系库 rollup 聚合所有方言先按 ts 范围收敛扫描量，修复 SQLite 每轮全索引扫描（#156） (83e49b7)

## [v0.8.0] - 2026-12-27

### 新增

- add v0.2.0 project inventory, pinned delivery batches and shared Kitex clients (ad26918)
- enforce project read scopes and filter clusters before pagination (9656d37)

### 修复

- 自动恢复不再把「数据缺失」当作恢复——缺测轮次不计未命中，告警保持并标明（#150） (cf359f2)
- 原始样本周期清理按 raw_retention_hours 生效，并以 rollup 游标为上界（#152） (8e18ec2)

### 性能

- 原始样本清理按单批耗时自适应批量，并在批间让出写锁（#152 后续） (8561033)

### 测试

- check early Kitex shutdown errors and unblock the waiting call (5176b94)

### 其他

- Merge pull request #155 from tuxbuddy/feat/integration-sdk-v020 (b02708f)

## [v0.7.0] - 2026-12-25

### 新增

- 支持显式绑定已有账号到统一身份 (#151) (265bf77)

### 修复

- 指标规则聚合与证据查询按写入存储选路，修复 ClickHouse 部署告警不触发 (f016a2c)
- 测试夹具适配 RepositoryTask.FinishedAt 指针化（ms#118 后续） (def26cc)
- RepositoryTask.FinishedAt 指针化，MySQL 严格模式不再拒载（ms#118 实测发现） (863e293)
- 行为开关纳入配置面，本地 YAML alert.* 可设且 env 仍优先 (8d51a1e)
- 本地 YAML 键面与 Config 声明对齐，74 个只能走 env 的键可走 YAML (fb71d3a)
- YAML 缺省层 0 值二义与 Load 可重入，指标分层恢复文档缺省 48h (9e95f47)
- 验证窗锚定基线，后窗不复用基线样本，杜绝窗口重叠假成功 (1d01626)
- 接线 server.mode/超时、log.* 与死键段落，Load 启用严格解码 (1526ebc)
- 显式 CONFIG_PATH 缺失/不可读时启动即报错 (b639f8a)

### 重构

- 清理 /trpc.* 残留分支与 gen-legacy-trpc-descriptors.sh (a809d47)

### 文档

- Linux+MySQL 千节点复跑报告与双副本接管实证（ms#118） (245d94b)
- D1 决策注释对齐终态（centos/rhel 不借 Rocky 流已定案） (00fd56c)
- 清理 PARITY.md 已下线的旧 TCP/旧库迁移条目及 deploy README 漂移 (7216881)
- 清理 README 中已下线的旧协议/旧库迁移与历史映射描述 (2ffdcc8)

### 测试

- 新增现网 YAML 严格解码自检（LIVE_YAML_PATH 显式开启）；CHANGELOG 补严格解码升级注意（Refs #147） (644bea6)
- reflect.Ptr 改 reflect.Pointer，过 govet inline 检查 (b199e12)

### CI

- 补 README License 声明与 LICENSE/NOTICE 一致性检查 (6e14f9c)

### 杂项

- pin runtime base image to alpine:3.25 (820d64b)
- 补 GPL-2.0-only LICENSE/NOTICE；删除无引用的 internal/protocol 死代码 (8e5dbed)

### 其他

- Merge pull request #146 from tuxbuddy/docs/cleanup-parity-stale (a4d9444)
- Merge pull request #145 from tuxbuddy/docs/cleanup-readme-drift (95585a4)
- Merge pull request #126 from tuxbuddy/chore/cleanup-trpc-residue (d658437)
- Merge pull request #125 from tuxbuddy/ci/license-check (8722876)
- Merge pull request #124 from tuxbuddy/chore/license-gpl2-cleanup (454d80f)

## [v0.6.0] - 2026-12-24

### 新增

- 合入私有 CA 支持和 HTTPS 验收 (#123) (d4df6c5)
- 为 HTTPS 客户端和预检程序增加专用 CA 证书包支持 (47d0a67)
- 合入面向 Fuxi 和其他服务的独立 SDK 与主机预检 (#122) (e5dd675)
- 绑定 Fuxi 环境和项目，跨进程验证独立依赖版本与权限边界 (a31e24a)
- 支持 Fuxi v1 主机单元和跨语言流水线 JSON 预检工具 (fd7a2cd)
- 发布独立 Go 客户端，支持 NNS、Kitex、HTTPS、批量主机预检和只读查询 (39036a6)
- 对齐节点和仓库分页，按项目校验任务并支持仅查询命令执行状态 (5998c67)
- 提供项目隔离的主机批量预检快照和 Kitex 类型化错误，更新 OpenAPI 契约 (12f9a21)
- 新增仅限单项目主机预检的 agents:observe 服务账号 (48cea27)

### 修复

- 对齐审计请求 ID、服务身份契约和跨服务链路追踪 (938ee60)
- 按实际在线枚举转换节点，按项目与在线条件过滤后再分页 (8a8f868)

### 文档

- 说明 Fuxi 和流水线接入、权限边界、版本升级与发布验收 (27e4f7b)

### 测试

- 用同一套服务鉴权和数据校验 HTTP、NNS 与固定地址 Kitex 客户端 (2ba4312)

### CI

- 独立发布 Go 模块、六个平台的预检程序、契约与 SHA-256 清单 (12eadfb)

## [v0.5.0] - 2026-12-24

### 新增

- 标准 RP-Initiated Logout(POST+id_token_hint)、UserInfo sub 核对、移除自研 peer 退出 (705a90a)

### 修复

- 登出表单 CSP form-action 同时放行回跳本站 (c863e20)
- 响应超过字节上限时返回错误，不再静默截断成功响应 (c19af1c)
- 归一化 issuer 尾斜杠，统一会话比对与登出票据口径 (68e9c66)

### 重构

- 删除兼容回退并深度优化登录/登出热路径 (1eb4930)

### 杂项

- 配置迁移到 etc/ + oekit LoadBootstrap YAML (df89db4)
- e2e 中间件镜像升级（mysql 8.4 / clickhouse 26.8） (bb956c2)

### 其他

- Merge pull request #121 from tuxbuddy/chore/etc-config-20261223 (4e6e5c0)
- Merge pull request #120 from tuxbuddy/chore/middleware-upgrade-20261223 (98c76d3)

## [v0.4.2] - 2026-12-23

### 修复

- 用整数时间分组并按完整窗口汇总，避免重复计数和跨网逐行回写 (49c33d9)
- 修复 MySQL 历史数据分批清理的 1235 错误 (f37073c)

### 测试

- 隔离终端长轮询并发写入，校验退出唤醒与游标续读 (a758021)

## [v0.4.1] - 2026-12-23

### 修复

- 避免 MySQL 最新值批写死锁，保留各主机最新采样 (78f1c7c)

### 测试

- 用例结束后关闭连接池，隔离多轮 SQLite 共享内存测试 (2b90f66)

### 杂项

- oekit 直接依赖追平矩阵最新（pkg v0.88.1 等）并同步版本矩阵 (2fcfa06)

### 其他

- Merge pull request #119 from tuxbuddy/chore/dependency-upgrade-20261223 (829294c)

## [v0.4.0] - 2026-12-23

### 新增

- 为 Ark 提供实时部门授权并支持同浏览器统一退出 (1cb3342)
- authorize project asset context queries through Ark (09b4330)
- back-channel logout 合并 ApplyLogout 原子吊销流程（RecordLogoutJTI+按 sid/identity 删会话，适配 v0.3.0 会话域演进） (a4e9805)
- 内置上游模板补全版本清单并支持种子升级传播 (1916a3c)
- 安全基线域——data_type=45 摄入+引擎范围对账+parity API+默认关调度（TuxBuddy#35 一期, manage-service#116） (69b478f)
- 去 OpenCloudOS 缺省假设——产品定位通用多发行版管理平台 (20c172c)

### 修复

- 保留未知结果，防止并发重跑重复派发和清理误删 (d6b2a1c)
- 上游错误、失败摘要与插件文件名按 UTF-8 边界截断 (a8efcb0)
- 一次性旧数据修复记账跳过，避免大库每次启动全表扫描 (4ab1721)
- default to workbench while preserving explicit dashboard links (8c82258)
- 投递重试改条件更新，避免并发送达后被覆盖回 pending (8f00423)
- 节点任务完成/取消改 CAS 状态转换，阻止迟到上报覆盖取消或重派任务 (a883ae9)
- 上传暂停/恢复加状态守卫，不再覆盖合并中会话 (5b099b9)
- 统一校验时间窗与 agent_id/project_id 查询参数，非法值返回 400 (e3ff091)
- 存储节点 base_url 校验并在探测失败时兜底，避免非法地址导致 panic (6060feb)
- 仓库包分片合并原子抢占会话，失败退回允许重试 (1b021c7)
- 事件列表分页统一归一并回显实际分页 (3e2bb94)
- 分片合并原子抢占会话，失败退回允许重试 (c506445)
- 订阅读取瞬时错误保留重试，不再误标 dead (3123e13)
- 仓库源/安装源/事件订阅统一校验 http(s) 绝对地址 (15f986f)
- 漏洞发现对账按来源隔离，避免 OSV/OCSA/插件互相误清 (ef87846)
- 唤醒池保留等待者、关闭会话即时唤醒，输出截断按 UTF-8 边界 (b16f633)
- 分片上传合并后校验实际大小并拒绝 .. 文件名 (0d27305)
- 事件/验证/中继审计列表统一分页归一并回显实际分页 (36dbdb7)
- 内容去重限定项目作用域，跨项目共享 CAS 但各自建行 (4e196d4)
- 单任务采样失败不再中断整轮 worker，避免队头阻塞 (5fa835e)
- PDF 提取持续排空管道避免大输出阻塞，截断回退到 UTF-8 边界 (c7c9ceb)
- 跨副本登录节流与缓存代际改为事务/原子更新，补并发回归 (fe8289f)
- 归一严重度与分页，修复列表按语义严重度排序 (312624d)
- 终端输入回执回填改用布尔 TRUE，兼容 PostgreSQL 启动迁移 (1d64db6)
- check body close and register asset context biz tool (be9944c)
- golangci-lint-action 用精确 tag v10.0.0（上游无 v10 浮动 tag） (1793184)
- run 终态回填补 ops_task_id——finish 字段表漏项导致任务关联恒为 0（20 集群联调实证） (121ba31)
- BaselineConfig env 双胞胎漏绑——BASELINE_SCAN_ENABLED/INTERVAL 不生效（#116 部署联调实证） (54c2bad)

### 性能

- rollup 追赶整段桶一条聚合 SQL、upsert 收敛为范围 SELECT+逐行 ON CONFLICT、latest 单条批量 upsert (17357b2)

### 文档

- 台账补充制品合并中会话清理与事件瞬时错误重试语义 (a86c17b)
- 补齐多副本周期入口协调台账（rollup/扫描/事件/中继等） (5d67626)
- 明确 Ark 资产数据来源、Manage 职责及接入范围 (feb3fe5)

### 测试

- 并发种子回归改用 WAL 文件库，去掉内存库重试掩盖 (168c70e)
- 假 SMTP 夹具改 mutex+快照——消除 send on closed channel 竞态（CI test 偶发红） (37824e7)

### 杂项

- 升级 GitHub Actions 运行版本（checkout v7 / setup-go v7 / artifact v7·v8 / golangci-lint v10 / gh-release v3） (4c900d4)
- oekit direct deps 追到最新（pkg v0.85.0、gormx v0.19.0、logx v0.16.0、metrics v0.5.0、redisx v0.24.0、tracing v0.8.0）、x/crypto v0.61.0→v0.62.0，同步钉版矩阵 (3615feb)

### 其他

- Merge pull request #115 from tuxbuddy/chore/dependency-upgrade-20261220 (3bd6752)

### 其他

- gofmt service.go——修复并行提交未格式化导致的 lint gate 红点 (10b94a4)

## [v0.3.0] - 2026-12-20

### 新增

- rollup 长窗口补尾拼接——原始层补齐最新几分钟（封口滞后不可缺数） (b47dee7)
- CVSS v3 本地算分(D2)+ 插件发现入库面(data_type=44,#123) (7e54b36)
- OCSA 公告源接入器——OpenCloudOS CSAF v2 拉取+本地匹配(TuxBuddy#32 分期 3,#113) (128a423)
- CVE 修复面——FixPlan 按包聚合预览 + Remediate 走 ops package_install 双门控下发(TuxBuddy#32 分期 2,#114) (cb94a5a)
- CVE 发现面——OSV querybatch 匹配引擎+扫描调度(默认关)+ parity 5 路由(TuxBuddy#32 分期 1,#112) (0966128)
- 上游模板多发行版扩展——内置模板种子化(18 条 OpenCloudOS/CentOS Stream/Rocky/Alma/EPEL/麒麟 V10/Ubuntu/Debian)+ supported_versions/architectures 字段 + 内置行只读守卫 + 预检 rpm 族扩 rocky/almalinux/kylin/fedora + legacy 适配层透出数组 (ee1b2bb)
- 仓库任务投影补齐、output 长轮询、会话级 JWT 复用 (#21 #95 #100) (2e305c9)
- 接入 oekit 新驱动/元数据/JWKS 能力并移除 go-oidc 依赖 (e633460)
- 指标规则聚合下推与持续语义、告警契约修复、通知异步化 (#94 #97 #92) (1a2d880)
- single-node local map cache fallback when Redis is unset (e97ff44)
- 轻量分层存储（rollup+latest+分批清理），简易监控零额外组件 (49cdf48)

### 修复

- 多副本两单——种子并发兜底(#110)+ 防爆破/用户缓存跨副本共享(#111) (92d0d43)
- 兼容面下线收尾——race 显式包列表去 tcp 换 vuln/plugindata、run-real 脚本 migrate-legacy 段改注、allowlist 备注、bootstrap gofmt (a793dc1)
- oidc_provider resp.Body.Close 补错误检查——e633460 新增代码 errcheck 红灯 (4cabdae)
- 收敛 lint——测试补错误检查、文案 fmt.Fprintf、移除已被多渠道面取代的 webhookNotifier 构造（webhook 类型保留供测试注入） (340efd5)
- 任务终态巡检 (status, updated_at|finished_at) 复合索引、emitted 有界去重与巡检抖动 (#101) (73a3fa8)
- LeaseTargets 改造为事务外 SELECT + 事务内 CAS、DAO 纯读事务静态检查 (#99) (dd1ee53)
- agent 监听器请求体上限可配、非上传路由 Content-Length 早拒、CRL 响应进程内缓存 (#102) (8af73d2)
- 输入投递租约+确认防丢命令、会话属主鉴权、创建会话节点门禁与浏览器轮询空闲口径 (#96) (df26b33)
- 轮询路径固定开销——空闲清理移入后台巡检、令牌鉴权缓存、长轮询与终端限流拆分 (#95) (27065a4)
- 修复 bpf 两表 ObservedAt 加索引时截断的结构体标签——json tag 被吞进 gorm tag 导致 API 输出 PascalCase，openapi 契约快照与 parity 用例双红 (f064882)
- 保留期清理分批、webhook 业务码按渠道区分、SMTP 超时预算、会话续期节流 (#93 #92 #98 #100) (aef44e5)
- 修复 PG rollup 冲突表达式、Overview SQL 聚合与 perf1000 观测 (#89 #90 #91) (2ab8fb1)
- rollup 测试跨小时边界抖动与 ineffassign（lint 门禁） (0d9250d)
- 克隆 machine-id 按 MAC 隔离身份，消除共享 agent_uuid 令牌互踢 (#88) (0053450)
- bootstrap.go import 排序（gofmt 门禁） (61bdb14)

### 性能

- Redis 节流心跳 DB 持久化，降低 agents UPDATE 写放大 (#107) (70e28e3)
- Redis 共享 agent 鉴权缓存与多副本即时失效 (#106) (901204c)
- 热点路径窄字段查询与告警项目级复用 (#105) (65e2eb6)
- 审计批量落库扩容与指标上报 TTL 缓存 (#103 #104) (6f76d39)

### 重构

- 上游红利两则——OSV 重试收敛 retry.DoValue + 认证缓存 EvictLRU (e2e8c46)
- 兼容面整体下线——legacytrpc/legacy TCP 网关/迁移工具/探针全删(吃改进红利) (78a146a)
- route sqlite via oekit gormx and avoid direct go-redis import (c100260)
- oekit breaker 熔断降级 + miniredis 故障恢复测试 (#108) (2d6ed36)

### 测试

- 只读事务静态检查合并后收回 metric.go/alert.go 豁免，补链式写动词 (23d051d)

### 杂项

- 版本矩阵同步 pkg v0.84.0（随 bump 同批，deps-drift 门禁要求；证据=全仓测试绿 + CI 重跑） (6609ee8)
- pkg v0.83.0 → v0.84.0（oekit BOM 对齐，缓存 EvictLRU/CloneOnRead/GetEx 能力面可用） (be6ea11)
- 同步契约快照（并行提交的处理函数注释漂移） (f282e2f)
- 切换到 oekit 正式版本（gormx v0.18.0 / kitex v0.12.0 / redisx v0.21.0 / authx v0.20.0） (9b69b5c)
- 契约快照同步 TaskItem 投影字段与 output wait_ms 参数 (28c554c)

### 其他

- auth_throttle.go gofmt (b3fbbac)
- 删未用的 fullAdvisoryRef(golangci unused) (6b3b1b4)
- staticcheck S1011——names 循环 append 换展开(FixPlan) (4abde69)
- gofmt（auth 会话/服务两文件对齐） (a0c4594)
- gofmt（TouchIntervalSec 对齐与 purge_test 注释） (667070b)

### 其他

- Merge feat/service-alert: #94/#97/#92 告警域深度修复 (37d8d8b)

## [v0.2.0] - 2026-12-19

### 新增

- 空闲会话兜底关闭（30min）与保留期清理（7 天） (1dfc287)
- 远程终端会话式 shell 控制面（会话/输入/输出轮询 + 审计） (2d6cdc5)
- 多渠道告警通知与规则模板（webhook/邮件/钉钉/企微/飞书） (e21119b)

### 修复

- push 触发收窄到 main 分支——tag push 重复跑 CI 且 lint only-new-issues 取不到 patch 误报存量问题 (649bfb5)

### 文档

- 告警中心与远程终端能力说明 (46572d9)

### 杂项

- 合并 v0.1.1 后同步契约快照 (dfb933c)
- 重新生成契约（告警渠道/规则模板/远程终端路由） (f45168c)

## [v0.1.1] - 2026-12-19

### 修复

- oekit/pkg 升 v0.83.0 同步版本矩阵，修复 deps-drift 门禁 (7768bfe)
- 保留 ai-service 4xx 业务状态语义 (#87) (20897b6)
- 兼容 PostgreSQL 标识符引用与并发建表锁 (fe16481)
- 修复 SQLite 多副本并发启动建连 SQLITE_BUSY (c732cd4)
- 修复事件多副本在线状态竞态与投递租约边界 (a77a594)

### 文档

- 同步 OIDC 回调描述（SSO 中转页路径） (ddc5546)

## [v0.1.0] - 2026-12-18

### 新增

- OIDC 登录 P0/P1 加固（DB 共享会话/身份主键/登出/SSO 回调页） (67f7778)
- OIDC state 改为加密 Cookie，收紧首次登录账号策略 (8b1a13d)
- 内核事件主存储切 ClickHouse，插件 latest 查询下推并清理孤儿资产 (3c0e141)
- 插件原始数据切 ClickHouse 并提供 SQLite 回退；指标表补 TTL (825be2c)
- 流控限额配置模型/校验/清单渲染与契约 (#105) (8e6026b)
- HA 双上游配置模型/持久化/清单渲染与契约 (#104) (245ceff)
- 节点 E2E 配置模型/持久化/清单渲染与契约 (#103) (ac65de9)
- 1k 并发流压测工具与入口 yamux backlog 扩容 (#20) (dfeb4bb)
- manage-service 内置中继入口与 HTTP 反代/热重载 (#83) (bdfce57)
- ACL 规则管理与 OPEN 审计查询/上报 (#82) (4ed3f73)
- 控制面签发/轮换/吊销中继节点证书并绑定 node_id 身份 (#81) (0b42d6d)
- 配置面支持 telemetry 开关与 push_interval 渲染下发 (#102) (888f622)
- 新增 /api/v2/ai/* BFF 代理，修复 cookie 会话模式 AI 401 (#85) (22926db)
- 中继节点配置面——CRUD + 插件清单渲染/下发（plugin_action configure） (5e9cfee)
- 摄取侧同步 profile.oncpu kind 与黄金向量（manage-agent#84） (de780ec)
- kind 表同步 kernel.hung_task / kernel.softlockup 内核异常事件（manage-agent#73） (de1255f)
- kind 表同步 blockio 三段定位与 IO 大小分布（manage-agent#71） (1202f0f)
- 服务身份校验中间件——RPC metadata 携带服务账号,拒人类 JWT (#19 收尾) (eb54406)
- 资源 Provider 扩展——内置 inventory/k8s/agent Provider 与只读资源面 (3fedb45)
- 外部告警入站接入契约——Alertmanager/Prometheus 推送进闭环发现阶段 (#38) (6eca8bc)
- 磁盘健康指标落库与坏盘告警规则——metric 阈值规则族 + 证据回溯 (#37) (187e83b)
- 发现梯子（NNS→静态回退→静态直连）+ trace 透传缺省开 + 服务端 trace 恢复接线（#36） (cc66f7e)
- 指标与内核事件的 OpenTelemetry 语义导出——映射表/缺省关闭/有界队列背压 (#39) (11ae6ae)
- 服务间调用治理——按服务名发现 + 熔断 + 换实例重试 + 多级降级客户端（#35） (00435fd)
- 进程级 Top-K 指标序列产出面——上报契约/指标面存储/高基数上限/查询 (#54) (d959b87)
- 只读 k8s.node / container.instance Provider——agent 侧采集、控制面零凭据 (manage-service#40) (bf38d43)
- 配置面接入 Nacos——dataId 命名口径 + prod 后缀强校验 + 热更白名单 + 本地回落（#21） (bc3f345)
- 摄取 cpu.throttling 节流证据——kind 表/严重级/诊断联动/查询回归(manage-service#47) (3483c10)
- 高危审批改一次性凭证绑定 params 哈希 + 覆盖率度量 (manage-service#48) (39d9b3b)
- bpfevent 同步 18 kind——blockio.error/disk.smart/memory.edac 按向量序补齐(data_type=42 摄取不再 unknown_kind 拒收) (40e0ad2)
- 修复效果验证任务——修复前后指标对比与证据回填（#31，闭环第 8 阶段） (b503fb5)
- 周期入口多副本协调——LeaderGate 领导门 + 全量台账（#22） (3da1d64)
- 审计模型补 request_id/服务身份/业务语义动作 + 查询扩展（#33） (da0b460)
- 业务写接口幂等键——命令下发/运维与仓库任务写面去重回放（#29） (85bbd93)
- Profiling 制品落保留期与孤儿清理 —— 节点侧制品带过期时刻 + CAS 引用计数回收 (#53) (291d6c4)
- 原始层响应显式标注 granularity=raw —— 粒度契约不靠省略字段表达 (#44) (a6949ff)
- 落存储层 rollup 降采样 —— 1m/5m/1h 三层 + 按窗口选层 + 粒度标注 (#44) (8d90da5)
- OIDC RP 单点登录对接平台统一身份 —— PKCE + JIT 建户 + back-channel 登出联动（#23） (d1047d7)
- 出站变更事件——Webhook(HMAC+重试+熔断) 与 SSE 推送节点在线/任务终态（#18） (19944d9)
- 对内 Kitex RPC 服务面 + NNS 注册发现 (1d9ad50)
- 服务级非交互凭据 service account / API Key —— 签发/吊销/轮换 + X-API-Key scope 鉴权（#17） (dfb9420)
- ClickHouse 镜像表补表级 TTL + 周期 purge，与关系库 RetentionHours 同源同参 (#43) (52bb88d)
- 发布机读 API 契约（OpenAPI 3）+ CI 漂移门禁 + /api/v1/openapi.json（#16） (de1e2cb)
- 客户端证书吊销/状态查询 API + CRL 代际失效的 blocked TLS 准入（#30） (cf915af)
- 接入令牌 TTL/吊销 + 接入面按 agent 限流 + 监听器明文告警（#34） (0fb73f3)
- JWT 吊销面——jti 签发 + 登出黑名单 + 联动批量吊销 + 管理员吊销 API（#32） (4085a34)
- 心跳 persistence_stats/edge 块解析与控制面查询（manage-agent#42/#43 配套） (2611426)
- 自助升级控制面——清单发布/事件上报/状态查询端点（manage-agent#38 M4） (fd2c399)
- 全量 HTTP 路由清单与漂移检测——routes.json 单一真相源 + parity 接线完整性（#13） (2f516f0)
- 自助升级清单发布/制品直链/事件上报端点（M4） (352ebd7)
- 资源 Provider 扩展机制——契约/注册表/内置 inventory Provider（#7） (5abd6cb)
- 内核异常告警规则与 L1→L2 自动限时诊断联动（#10） (f88749e)
- HttpOnly Cookie 会话与 CSRF 双重提交（manage-frontend#3 后端配套） (c86c20c)
- 稳定 resource_id 资源标识层与项目内解析入口 (#6) (10ba0b6)
- 远程内核诊断任务下发/取消/证据回传，并入统一 Task Domain (#9) (1e83ee1)
- 命令/运维/仓库任务统一 Task Domain，补齐 Unknown 状态与对账语义 (#3) (d20f607)
- eBPF 直方图与内核事件摄取，对齐 bpf-event/v1 遥测分级契约 (#8) (2a03cbb)
- Legacy Adapter 旧入口调用量指标 + 鉴权审计对齐新协议 (#5) (288bb43)
- 仓库任务改用数据库租约+Fencing Token，注册边界收紧到一次性令牌 (#1 #2) (bd3bf4e)
- 仓库同步/发布/迁移改用数据库租约与 Fencing Token (c22c8d0)
- 一次性注册令牌，release 模式禁止共享令牌注册 (9007b78)
- 审计日志接口支持 from/to 时间范围筛选 (70c5686)
- 旧 tRPC 契约前缀 ocmanager -> manage，与前端改名对齐 (9caec13)
- 软件包补「入库时间」（CreatedAt） (cbcfbe4)
- 软件包列表透出「来源」（sync / upload） (f9bb0fc)
- 仓库节点页补「仓库分发 / 空间检查 / 最近任务」聚合接口 (377ee73)
- 主机资产四类落库与下发（users / nics / disks / pci） (f3d1794)
- 任务执行节点与失败摘要的响应字段 (bc4153f)
- 环境创建人 + 仓库任务开始时间/触发方式（对齐原版列） (a6d1334)
- 仓库列表聚合包数量、内容大小、最近同步与发布版本 (4126ca5)
- 失败原因可读——任务列表直出原因，超时文案中文化 (b381e1c)
- 实例发行版/内核筛选与仓库节点注册、安装、升级 (a6e20a1)
- 新增执行记录与运维任务的归档清理接口 (eee9402)
- 新增移除部门成员接口 DELETE /api/v1/projects/:project_id/members/:user_id (3648a22)
- 审计日志保留期清理(原表只增不减) (9efa0f3)
- oekit 能力落地与传输层深度修复(Lockout/限流/熔断/缓存/GoSafe) (9238c5a)
- legacy tRPC compatibility (JSON + binary), TCP large-data, plugin/AI extras, module path tuxbuddy (3485f9e)
- repository profile migration and dashboard/organization support (bb3e2c8)
- storage distributions, AI session extras, allowlist enforcement, compose (94b4e89)
- agent connection/kick, AI search/cancel/summary, instance relations (dcd1251)
- storage-node distribution, inventory upsert, instance relations, cert renew (305bc1e)
- repository batch/preview/GC, signature quarantine, business hierarchy (38bf1a7)
- legacy TCP metrics, async repo tasks, upstream profiles and filters (db318f1)
- user administration, project delete, catalogs and favorites (298670d)
- remote node sync/publish computation (ac02f87)
- copy legacy ClickHouse os_monitor metrics (7f01d0e)
- file_pull upload and package_install over legacy frames (dd2dbb0)
- bridge restart and agent config push/fetch command frames (e0a98bc)
- remote storage-node worker and real remote migration (a0f3c67)
- push upgrade/run_artifact tasks and serve artifacts over the legacy frame protocol (965fdc8)
- align manage-service with 旧系统 control plane (094a0ad)
- manage-service 初始版本（CloudWeGo Hertz + oekit；agent/认证/项目/仓库领域） (4e118a2)

### 修复

- 端口校验拒绝非数字或越界端口 (fb9eb4a)
- 显式开发密钥停用 OIDC，并限制 JIT 长 claim 列宽与 state Cookie 体积 (54b1ad3)
- 迁移锁先查后插消除启动 ERROR 日志；补充插件 latest 表文档 (58156de)
- 内置入口节点日志接入 service 日志器 (aa7dccc)
- Call 的 acceptable 谓词将成功(nil)判为可接受，修复熔断器恒开 (5763541)
- 客户端禁用 keep-alive，避免复用服务端已关闭连接触发熔断 (cef37ba)
- 生产环境 GORM 日志降为 Warn，sqlite 显式传连接池选项 (#86) (56888ad)
- HTTP 中间件审计将证书签发记为 certificate.issue (#81) (9863f23)
- 签发证书审计语义动作区分 certificate.issue (#81) (4d99407)
- 事件订阅/投递查无记录返回 404 并补鉴权白名单测试 (#84) (1930e19)
- validatePrefix 改正逻辑判断——staticcheck QF1001 De Morgan 告警（lint 门禁） (e585723)
- agent-releases 公开放行收窄为 manifest/artifacts——status 查询恢复 JWT 注入 (5a6bf55)
- agent 拉取任务时空 params/result 不再 panic 500（#74 回归） (28c1a3c)
- k8s-resources 主监听器补注册——仅连主监听器的 agent 上报恒 404（TuxBuddy#9 演示发现） (299b8b1)
- deps-drift 矩阵补 httpx v0.16.3 + 三文件 gofmt——修 de1255f/d740746 双红 (ae85504)
- 审计补 remote_addr 双留档与操作人 user_name 别名，yaml 可信网段配置打通 (#64) (f221d6b)
- agent 侧 diagnosis-tasks 拉取/回报端点补进主监听器 + 创建时能力近似门禁 (#74) (c9ba44d)
- 来源 IP 只信可信代理网段，转发链头原样留档（#64） (a7e05ad)
- agent 面诊断拉取/回报路由双监听器注册——仅连主监听器的 agent 恒 404（#74） (ec221c2)
- 内置命令重写为特权面兼容的单 argv 形态 + 下发前预检 (manage-service#60) (6d5920b)
- 下发前节点能力门禁——老版本 agent 拒绝下发而非静默超时 (#62) (53ee1d4)
- 未配置 AI_SERVICE_BASE_URL 时创建会话显式 503，废除 id=0 假成功 (#61) (7023120)
- /metrics 加 Bearer 抓取鉴权，缺省端点关闭 (#66) (73e593c)
- 上传/下载归属校验，越权读 404 不泄露存在性 (#79) (5a60d2d)
- 控制台安全响应头（CSP 缺省 Report-Only）+ 文档页哈希放行 (#73) (b4fffd3)
- CSV 导出公式注入中和 + hostname/maintainer 源头校验 (#72) (e5e1693)
- 物料列表/详情/下载按项目隔离，堵住跨部门直连读取 (#75) (0420767)
- /api/v1/agents 按 project_id 走项目级数据范围，非成员 403 (#76) (a9704c3)
- 未知路由/方法统一 JSON 信封，405 带 Allow，探针全公开 (#77) (34f7534)
- 用户/环境/部门唯一性冲突改中文提示，业务码 1005 不变（#65） (cc5d12e)
- from > to 时间窗返回 400，logs/browse 共用同一套校验（#67） (ddda8c1)
- 改密/重置/禁用/删除统一吊销服务端会话——旧 manage_session 立即 401（#70） (75a899b)
- 登录锁定改分层节流——递增延迟+短时锁定、正确密码锁定期内可登录、中文提示+Retry-After、锁定/解锁审计（#71） (a3a8c2e)
- Top-K 改走指标面选层存储——CH 启用时随镜像面读写（ADR-0002 §决策 1 路径 A） (ac96704)
- gitleaks 豁免 rpcx 假 trace id 字面量;inbound.go Fprintf errcheck(双红) (7ff0fb7)
- profile 更新改成真正的 PATCH 语义 (f753121)
- agent 拒绝执行回执落 failed，删节点当轮收尾在途任务 (1140c5e)
- POST 清单发布归 JWT 面——IsAgentEndpoint 按 method 分流清单路径 (39391f3)
- 矩阵补 oekit/httpx+nns-endpoint 登记;caller_test errcheck(lint/deps-drift 双红) (be7a54a)
- 清单 GET 公开只读——配了共享令牌时不再被 401 挡下 (dd77b9c)
- 同步 oekit 版本矩阵台账（registry/nacos、registry/nacosimpl 抬版后未登记） (4eb12b1)
- 镜像表 TTL 表达式与 purge 时间戳修正 —— 真实环境暴露的两处静默失效 (#49) (4eec8a9)
- 无桶样本不计入分母也不计入分布 —— 保持分母与分布同源 (#45) (cff9f8a)
- 直方图合并按样本结转 + 分布与分母同源 —— 修稀疏尾桶错并与分母失配 (#45/#46) (39a2f41)
- 修复主干 secret-scan 与 lint 红灯 (6c0a6af)
- 修复主干 secret-scan 与 lint 红灯 (99eaeee)
- CORS_ALLOW_ORIGINS 接线生效——空白名单缺省关闭不再静默通配 + 生产显式告警（#28） (cd01624)
- 制品直链改用 ServeFileUncompressed 流式发送 (a9e1a1d)
- 构建器镜像 golang:1.26→1.27(go.mod 已要求 go 1.27,GOTOOLCHAIN=local 下 1.26 直接构建失败) (a474fd9)
- 部门名称补唯一约束并把并发冲突映射为 409 (4e4a2e6)
- 主机列表支持设备类型与在线状态独立筛选 (1348234)
- 品牌前缀双收，修复改名后二进制 tRPC E2E 断链 (cd588bb)
- 资产上报按列宽截断并限制单类条数 (a3724e0)
- 单查仓库补齐统计，详情页概览不再显示「软件包 0 / 尚未发布」 (798a306)
- 手动同步不再被标成「定时」触发 (997e835)
- 任务列表真正下发 started_at/trigger (083878b)
- e2e-service.sh 固化 GOWORK=off——本机上级存在上游开发 go.work 时仓内 go build 进 workspace 模式报错（Playwright webServer 子进程不继承终端 export） (c781352)
- 插件快照写回前清洗重复名、空名与超列宽字段 (d18bb8d)
- 控制面按 agent 契约校验插件名、YAML 与文件名 (3cc9ab9)
- 审计命令改用 ausearch 查询，修掉非法 aureport 参数与失效回退 (4d66d10)
- 节点回空消息时列表原因不再空白 (9205718)
- 业务层级与部门补齐名称裁剪、父节点校验和重名保护 (069ae55)
- 部门改名校验空值、删除父部门不再留下孤儿节点 (67a382e)
- 租约超时后任务状态不收敛，永久停在「等待执行」 (fcd13c1)
- 运维任务 payload 必须是 JSON 对象 (f949e9d)
- PATCH 命令支持部分更新，不再要求整包提交 (8f4d1db)
- 修复 instance 测试包未使用导入导致 go test 构建失败 (cfdea9a)
- 宽时间窗口指标查询保留最新采样点 (115a6f1)
- 控制面 sqlite 补 _txlock=immediate，避免并发写 SQLITE_BUSY (ea66390)
- 删除节点级联清理资产数据，并清理历史孤儿记录 (117d2b5)
- 资产 IP 映射校验 IP 格式 (e9961d5)
- 同项目内集群重名返回冲突而不是 500 (404478e)
- 非法 JSON 请求体统一报 "request body is not valid JSON" (83443db)
- 校验 IP/MAC/设备类型格式，并禁止修改项目所有者角色 (9020ae5)
- 主机资产字段按列宽校验长度，导入失败信息去掉内部错误码 (e53e5b5)
- 部门「标识」不可重复 (2915d14)
- 分页参数归一并回显真实值 (ea480cf)
- 启动时清理仓库已删除的 AI 分析孤儿记录 (60c4efa)
- 删除仓库时级联清理 AI 分析历史 (c73b28b)
- 删除用户级联清理部门成员与权限覆盖，并修复历史幽灵成员 (07172a8)
- 未被领取的运维任务按超时收敛，不再永久等待执行 (205dd9d)
- auto-discover legacy proto root (recursive scan) (eb56c3d)
- 注册上报内核版本与设备类型，修正 status_count 语义 (1a830a9)
- restore gen-legacy-trpc-descriptors.sh (previous restore wrote an empty file due to a failed redirect); functional default path annotated (fcfa091)

### 性能

- latest 查询改读物化视图维护的最新序列表 (f5e64d6)
- 采样表 epoch 覆盖索引——聚合零回表免解析，修 6 图并发 5s/25s（#69 回归） (a54dbb1)
- /metrics/series 聚合下推 SQL + 显式截断语义 + 读并发闸 (#69) (9254aeb)
- 指标名维度表替代全表扫——/metrics/names 3.7s → 索引点查 (#68) (fd18a06)
- SQLite WAL+连接池、热表索引、收割节流与 N+1 收敛 (a6580b0)

### 重构

- YAML 加载与 ${VAR} 展开委托 core/config.LoadFile (1f0dbf2)
- 手写基础逻辑改用 oekit 原语 (930d9ed)
- 分位目标序抽成 targetOrder——消掉魔数 + 用例背书 (849e339)
- 拆分 schema 迁移与数据修复、迁移锁、prod 可关启动期迁移 (#26) (5560247)
- 仓库域执行层解耦——本地执行池独立限流 + 可执行架构边界（#11） (97221e6)
- 移除自建 LLM 会话主链路，AI 入口收敛转发 ai-service (#4) (f5508ff)
- 帧协议独立成 internal/protocol，去掉 gitee 间接依赖 (ec73557)
- transport 层 94 处每请求 NewService() 收敛为进程内单点装载——internal/app/services.Services 集合（bootstrap 数据层就绪后 Init、集成测试每用例 setup 装载绑定各自内存库，不引入跨用例单例）；parity handler 88 处改走 S() 访问器、legacy TCP 网关 6 处（每消息/每上传构造的实例分裂同病）改走 appservices.Get()；新增包内注释记录实例分裂两次线上 bug 与装载生命周期 (f3bade3)
- Run 272→201 行三段抽取——initDataLayer（db/迁移/种子命令/初始管理员 + 生命周期登记，svcDeps 集合返回）、startBackgroundWorkers（7 个保留期清扫/租约收割/定时同步后台任务单点收口）、startCompatListeners（旧 TCP 帧 + 旧 tRPC 二进制帧监听器）；后台 worker 从路由注册序列中解耦（注册顺序不变、worker 本就异步无时序依赖）。余量：transport 层 94 处每请求 NewService() 的组合根改造经查不可用单例快换——集成测试每用例 db.Init 新内存库 + DAO 构造期绑池，Default() 单例会绑死首个用例的已关闭池，唯一正解是 Register* 注入（审计原案），需独立迭代 (cf4b805)
- TriggerSync 159→82 行（逐源抓取循环抽 syncSources、终态摘要 switch 抽纯函数 summarizeSync——task.Succeeded/Failed 计数随循环推进语义不变）；ai/service.go 1093 行拆三文件——attachments.go（上传/下载/清扫/docx+pdf 抽文本 407 行）、analysis.go（仓库 AI 分析 142 行）、service.go 留会话/流式对话/上游调用（577 行）。Publish 130 行保持原样：线性流水线 + published 标记的 defer 清理横跨提交流程，强拆只会复制错误管道 (32c83bc)
- extras.go 2266 行巨石按子域拆分（同包纯搬移）——tasks.go 任务生命周期/调度/GC、quarantine.go GPG+包删除/隔离、upload.go 分片上传、storage_nodes.go 存储节点/预检/注册/迁移、remote.go 远端 sync/publish、upstream.go 上游 Profile/过滤/批量、distribution.go 分发/节点物料；extras.go 只留仓库删除/上游源 CRUD/库存导入（242 行）；packageNamePattern 随唯一使用方迁 upstream.go (2b2d5f9)
- 四组跨域重复收敛单源——① ParseProjectID×3（repository/agent/command 各一份，agent 版还是 strconv 手写而非 ids.Parse）语义单源 ids.ParseProject（gen handler 导出面保留委托）；② wrapDBError×2 → apperrors.WrapDB（agent 版缺 nil 判断——包装 nil 凭空造出数据库错误，统一修复）；③ requireProjectAdmin/requireAdmin 三域三份 → projectsvc.RequireAdmin 单源；④ 任务取消注册表 mutex+map 两份手写（repository 异步任务 + ai 流式回答）收编 internal/pkg/taskcancel 泛型件；⑤ 熔断出站封套两份同构（repository-node/clickhouse：typed 状态错误→4xx 可接受→熔断文案）收编 internal/pkg/upstream.Call（错误体截断 300 防大响应体进文案；ai 上游是流式形态不适用，保持独立） (1ce7f2a)
- 9 处手搓 truncate 收敛 oekit stringx 单源（字节预算位→TruncBytes 保列宽语义；agent 描述与插件名/版本按 rune 位→TruncRunes，修掉按字节腰斩 UTF-8 的隐患——ops 此前被迫自写 truncateRunes 打补丁即此因）；删除零引用的 internal/pkg/logger 整包 (2948d3f)
- 手搓原语收编 oekit——仓库锁换 concurrency/syncx.KeyedMutex（命中即拒/release 幂等，52→27 行）、materialize worker 池换 fanout.Map（限并发+保序+fn panic 收编进汇总错误不再打崩进程）、5 处裸 go func 换 async.GoSafe（bootstrap 双网关/repository-node 心跳/loadtest worker）；repository-node 日志换栈 oekit logx（kv 风格 + fatal 出口收敛，stdlib log 清零） (e8dc072)

### 文档

- 头部状态改「生效中」——ADR-0002 已过审 Accepted (f49da50)
- 澄清质量四态的作用面——本表只派生 valid/stale（D5 复核） (098da7c)
- 分层原则按数据类写死双写/选层 + §2.7 实现状态 + G7 闭合 (d6494bc)
- §1 三行按事实更正 + §9 新增 G7（ADR-0002 §决策 1 归属不一致） (5f6371a)
- §2.7 回写跨仓事实——/proc 进程级 Top-K 按 topk. 契约上报 (9678cd8)
- 修 RPC 目录文档漂移，并加文档路径一致性门禁 (#55) (03cb66e)
- 存储设计文档同步 —— 存储层 rollup 落地（schema/TTL/选层/容量收益），G2 关闭 (#44) (7033a21)
- 合并 #18 后再生路由清单/openapi/PARITY 统计（366 条，events+release 两域并存） (8c5e68c)
- 存储设计文档同步 —— ClickHouse 镜像 TTL 落地，G1 关闭 (#43) (d20c512)
- 遥测存储设计文档 —— 分层/schema/TTL/降采样/桶合并与分位口径/时间对齐/高基数/资源关联 (#42) (a60234c)
- 遥测存储设计文档 —— 分层/schema/TTL/降采样/桶合并与分位口径/时间对齐/高基数/资源关联 (#42) (e5e3f74)
- 产品定位 —— 分布式系统观测与健康管理服务 (0cfffd2)
- 产品定位 —— 分布式系统观测与健康管理服务 (542e263)
- update parity matrix for legacy metrics, async tasks and profiles (a99d1c3)

### 测试

- 补 #64 审计来源 IPv6 回归——直连伪造头忽略 + 可信链多跳剥除 (11108ed)
- 跨仓契约字节级回归——agent 报文原样打摄取面再从查询面读回(manage-service#54) (8e8806a)
- POST 清单发布安全方案同步 bearerAuth（-update 再生成） (0c8c3b7)
- 清单 GET 期望改为公开只读（200）——原断言 401 与 #14 的公开豁免自相矛盾 (04e00a1)
- required_capability 端到端用例——控制面下发→节点拒收→状态可查 (manage-service#41) (830e606)
- rollup 真实环境行数与分位一致性验证 + 实测口径回写文档 (#52) (672cf1f)
- mysql 聚合采样 truncate 到分钟——now 恰逢 :59 跨桶 1/60 flake(存量,CI 实证) (0005cea)
- 1000 节点规模压测——cmd/perf1000 + 一键脚本 + 实测报告（#15） (f7c6950)
- legacy-trpc 脚本跟随前缀改名 ocmanager -> manage (4b7ccd6)
- 给 toTaskPB 的字段映射加护栏 (80fde05)

### 构建

- 版本信息注入下沉到 Makefile，任何构建都自带 commit SHA (762a329)

### CI

- 静态检查与漏洞/secret 扫描门禁 (#24) (089acab)

### 杂项

- Dockerfile 支持 GOPROXY/GOSUMDB 构建参数 (8aebd0c)
- 依赖升级至最新（oekit BOM v0.15.7 等） (d740746)
- 重新生成路由清单与 OpenAPI 契约（rebase 后按最新注册面刷新） (3cbcc98)
- 依赖地板追到矩阵钉版（oekit/oagentkit） (f56394a)
- 登记新增 oekit 模块到版本矩阵 (afe582a)
- oekit 版本钉版矩阵与漂移门禁 (#27) (e0cde72)
- 全依赖升级——oekit BOM v0.15.7 + 生态最新 (4245aca)
- 升级依赖至最新版本 (f9b30ba)
- .gitignore 排除本地 .worktrees/ 检出目录 (f706577)
- oekit BOM v0.12.18 → v0.15.1 (4c6557d)
- Go 版本升到 1.27 (3400183)
- pkg v0.76.0 + concurrency v0.45.0 对齐 ai-service 地板（additive minor，BOM v0.12.18 锚定兼容面不变） (d961132)
- oekit 矩阵升级到 BOM v0.12.18 兼容快照（core v0.23.0/gormx v0.17.0/middleware v0.30.0/pkg v0.74.1/redisx v0.20.0/registry v0.11.4/concurrency v0.44.1，BOM 伞仓锚定兼容面） (12d7a95)
- 标记 oekit/concurrency 与 golang.org/x/time 为直接依赖 (ea069b4)
- 表层字符串统一 + 恢复 legacy tRPC/库存导出契约串（trpc.ocmanager.*、ocmanager.repository.inventory/v1 为兼容契约，不可改写） (e8a34a5)
- oekit BOM 对齐验证组合 v0.12.16 (83c76ef)

### 其他

- audit_ip_test QF1008——去嵌入字段 Engine 选择器(11108ed lint 红) (5ab744e)
- builtin_test gofmt(lint 红) (01bc828)
- rows.Close errcheck + QF1008 嵌入字段选择器(lint 红) (6d3e059)
- 全仓 gofmt(lint 门禁红:MS-D 七件系文件) (b15c4f2)
- OTel 配置测试 os.Unsetenv/Setenv 补 errcheck(lint 红) (a65ee59)
- 删除未使用的 trimSpace(lint unused 红) (cbd16a3)
- 全仓 gofmt(lint 门禁红:verify/diagnosis/services) (2a2d13d)
- alert/service.go gofmt(lint 门禁红) (c558983)
- r.db.Dialector.Name() → r.db.Name()（golangci-lint QF1008，去掉多余嵌入字段选择器） (#45) (51f6741)
- event.go gofmt(lint 门禁红) (d15754d)
- import 重排与对齐（goimports 机械格式化，零语义变更） (1a03675)

### 其他

- Merge pull request #58 from tuxbuddy/fix/manifest-publish-jwt (14475e0)
- Merge pull request #57 from tuxbuddy/fix/public-release-manifest (52423e8)
- Merge remote-tracking branch 'origin/feat/nns-rpc-service-discovery' (49f9bf6)
- Merge remote-tracking branch 'origin/fix/ci-red-main' (3a4b336)
- Merge remote-tracking branch 'origin/feat/rpc-nns-service-discovery' (5a0af98)
- Merge remote-tracking branch 'origin/main' (14d66a3)
- Merge branch 'origin/feat/agent-release-endpoints'——M4/M5 整合：清单发布+制品上传/直链（agentrelease）接线到主/agent 双监听器，清单读取改为「控制面已发布优先、流水线转发兜底」，事件上报统一走 selfupdate 入账面（分支侧同名 model/dao 事件栈移除，避免双表双注册） (1b962be)
- Merge remote-tracking branch 'origin/feat/rpc-nns-service-discovery' (3b78e82)
- Merge branch 'origin/feat/registration-token-and-sync-lease'（内容已被 bd3bf4e #1 #2 吸收：一次性注册令牌/租约 Fencing/依赖与 README 均为 main 更新版，树无变更） (7c7f6c6)
- Merge remote-tracking branch 'origin/main' (9b0f12e)
- restore functional default path in gen-legacy-trpc-descriptors.sh (1d28987)
- rename AI domain: AI -> AI (types/routes/tables/package) (6b960b6)

### 其他

- 可追溯发布面——release 工作流 + 版本/CHANGELOG 门禁 + 构建清单 (#25) (f4c56f6)

### 其他

- 部门总览主机列表按独立维度筛选（fix/hostlist-filter） (849aec0)

