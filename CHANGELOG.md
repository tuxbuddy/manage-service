# Changelog

> 本文件由 `scripts/gen-changelog.sh` 从 git tag + 提交信息自动生成，请勿手工编辑。
> 发版流程见 docs/RELEASE.md：`--new vX.Y.Z` 生成待发版段 → 提交 → 立刻打 tag。

## [v0.1.0] - 2026-12-14

### 新增

- 心跳 persistence_stats/edge 块解析与控制面查询（manage-agent#42/#43 配套） (2611426)
- 自助升级控制面——清单发布/事件上报/状态查询端点（manage-agent#38 M4） (fd2c399)
- 全量 HTTP 路由清单与漂移检测——routes.json 单一真相源 + parity 接线完整性（#13） (2f516f0)
- 资源 Provider 扩展机制——契约/注册表/内置 inventory Provider（#7） (5abd6cb)
- 内核异常告警规则与 L1→L2 自动限时诊断联动（#10） (f88749e)
- HttpOnly Cookie 会话与 CSRF 双重提交（manage-frontend#3 后端配套） (c86c20c)
- 稳定 resource_id 资源标识层与项目内解析入口 (#6) (10ba0b6)
- 远程内核诊断任务下发/取消/证据回传，并入统一 Task Domain (#9) (1e83ee1)
- 命令/运维/仓库任务统一 Task Domain，补齐 Unknown 状态与对账语义 (#3) (d20f607)
- eBPF 直方图与内核事件摄取，对齐 bpf-event/v1 遥测分级契约 (#8) (2a03cbb)
- Legacy Adapter 旧入口调用量指标 + 鉴权审计对齐新协议 (#5) (288bb43)
- 仓库任务改用数据库租约+Fencing Token，注册边界收紧到一次性令牌 (#1 #2) (bd3bf4e)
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

- SQLite WAL+连接池、热表索引、收割节流与 N+1 收敛 (a6580b0)

### 重构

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

- update parity matrix for legacy metrics, async tasks and profiles (a99d1c3)

### 测试

- 1000 节点规模压测——cmd/perf1000 + 一键脚本 + 实测报告（#15） (f7c6950)
- legacy-trpc 脚本跟随前缀改名 ocmanager -> manage (4b7ccd6)
- 给 toTaskPB 的字段映射加护栏 (80fde05)

### 构建

- 版本信息注入下沉到 Makefile，任何构建都自带 commit SHA (762a329)

### CI

- 静态检查与漏洞/secret 扫描门禁 (#24) (eb6dcb6)

### 杂项

- oekit 版本钉版矩阵与漂移门禁 (#27) (77200e0)
- 全依赖升级——oekit BOM v0.15.7 + 生态最新 (4245aca)
- .gitignore 排除本地 .worktrees/ 检出目录 (f706577)
- oekit BOM v0.12.18 → v0.15.1 (4c6557d)
- Go 版本升到 1.27 (3400183)
- pkg v0.76.0 + concurrency v0.45.0 对齐 ai-service 地板（additive minor，BOM v0.12.18 锚定兼容面不变） (d961132)
- oekit 矩阵升级到 BOM v0.12.18 兼容快照（core v0.23.0/gormx v0.17.0/middleware v0.30.0/pkg v0.74.1/redisx v0.20.0/registry v0.11.4/concurrency v0.44.1，BOM 伞仓锚定兼容面） (12d7a95)
- 标记 oekit/concurrency 与 golang.org/x/time 为直接依赖 (ea069b4)
- 表层字符串统一 + 恢复 legacy tRPC/库存导出契约串（trpc.ocmanager.*、ocmanager.repository.inventory/v1 为兼容契约，不可改写） (e8a34a5)
- oekit BOM 对齐验证组合 v0.12.16 (83c76ef)

### 其他

- Merge remote-tracking branch 'origin/main' (9b0f12e)
- restore functional default path in gen-legacy-trpc-descriptors.sh (1d28987)
- rename AI domain: AI -> AI (types/routes/tables/package) (6b960b6)

### 其他

- 部门总览主机列表按独立维度筛选（fix/hostlist-filter） (849aec0)

### 其他

- import 重排与对齐（goimports 机械格式化，零语义变更） (1a03675)

