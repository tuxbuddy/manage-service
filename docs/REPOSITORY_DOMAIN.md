# 仓库域与控制面解耦：领域边界与 Worker 契约（issue #11）

- 更新日期：2026-12-13
- 相关：本仓 #1（仓库任务数据库租约 + Fencing Token，本单的模块化前提）、
  #3（统一 Task Domain）、tuxbuddy/manage#2（控制面 HA 部署）
- 代码落点：`internal/app/repository/domain.go`（边界契约声明）、
  `executor.go`（本地执行池）、`node_tasks.go`（节点任务队列端口）、
  `locks.go`（互斥租约端口）、`boundary_test.go`（可执行架构测试）、
  `cmd/repository-node`（独立 Worker 进程）

## 手工上传包的索引路径

[节点故障演练](https://github.com/tuxbuddy/deploy/issues/28) 发现 v0.9.0 手工上传包的索引路径少了一层目录。上传记录中的 `Location` 以包目录为根，例如 `uploads/…`。RPM 的 `location href` 和 DEB 的 `Filename` 都以发布版本根目录为准，应指向 `packages/uploads/…`。同步包继续使用原有的镜像路径。

新上传在生成元数据时写入发布路径。已有上传会在下一次发布时按数据库中的包位置重建索引引用，再计算摘要及签名。历史元数据和原有不可变版本不会被改写。升级后请正常发布新版本，按新索引下载并校验包体，然后再切换固定到旧版本的客户端。旧服务包和旧索引仍需单独检查。跨副本缺少文件时还要恢复存储可见性，修复索引无法补齐缺失的包体。

在仓库根目录运行 `go test -count=1 -v ./internal/transport/http/mirror -run '^TestUploadedPayloadFromPublishedIndex$'`。用例在内存库完成上传和发布，通过实际镜像 HTTP 处理器取得索引，再按其中的地址下载并比对 SHA-256。RPM 和 DEB 分别覆盖新上传、模拟历史元数据、current 与固定版本，共 8 条路径。用同一用例对照 [e09a880](https://github.com/tuxbuddy/manage-service/commit/e09a880a0667fb4c21c1c1305a02868218db9615) 时 8 条都返回 404。修复后 8 条都可取回原字节，旧的错误路径继续返回 404。测试使用无执行内容的样例，不验证真实客户端安装、签名信任或节点存储。

## 现状与决策

仓库域是控制面体量最大的子域（同步/发布/分发/迁移/签名/隔离）。本单的
解耦目标是**执行资源隔离**（长耗时操作不拖垮 API、可独立限流与重启），
而不是微服务拆分。

**决策：单 go module 内的领域模块 + 独立 Worker 二进制。** 拆独立 module
会引入跨模块版本对齐、共享 model/dao 的复制或再抽包；当前收益（编译隔离）
远小于成本。以「边界契约 + 架构测试 + Worker 进程」达成同等解耦效果：
接口缝按端口化组织（互斥 / 队列 / 执行池 / 存储各收口为单一文件），未来
如需独立 module，按文件机械搬移即可。决策触发条件（满足任一即重评）：
仓库域需要独立发布节奏 / 需要独立扩缩容到独立主机组 / 其它子域频繁需要
仓库域类型导致契约面膨胀。

## 执行拓扑（验收第 1 条：长耗时操作不在 API 进程内同步执行）

| 操作 | 远程存储节点（kind=remote） | 本地存储（控制面本机磁盘） |
|---|---|---|
| sync | `SyncRemote` → `repository_node_tasks` 队列 → **repository-node worker** 执行 `WorkerSync`，结果 commit 后控制面落包索引 | `TriggerSyncAsync` → **本地执行池**（有界并发）→ `triggerSync` |
| publish | `PublishRemote` → 队列 → worker `WorkerPublish`（含 GPG 签名）→ 控制面落 revision | `PublishAsync` → 本地执行池 → `Publish` |
| distribute | `DistributeToNode` → 队列 → worker 拉取 revision 文件 | 本地分发（同盘复制） |
| migrate | `MigrateRepository` → 队列（文件清单 + sha256 对账）→ worker 按清单拉取 | 本地复制（租约 Validate 后落盘） |

远程路径的执行完全离开 API 进程；本地路径保留在进程内（部署形态不变），
但收进有界执行池（见下）。

## 端口与适配器（模块边界）

1. **控制面互斥端口**（`locks.go`）：数据库租约 + fencing token（可切
   `standalone` 进程内锁）。长任务编排触发前必须持有租约，写入收尾前
   `Validate`，旧持有者的迟到写入被拒——这是 #1 的语义，也是本域所有
   编排入口的统一前置。
2. **节点任务队列端口**（`node_tasks.go`）：`repository_node_tasks`
   持久化队列 + 10 分钟租约 + 心跳续租 + reaper 回队 + 取消后不再可领取。
   与 #1 租约方案共用同一套任务语义，不引入新中间件。
3. **本地执行池**（`executor.go`，本单新增）：`LocalExecutor` 有界并发
   （`REPOSITORY_LOCAL_WORKERS`，缺省 2）+ panic 隔离；池满显式 429 而不是
   无界堆积 goroutine。**验收第 2 条（独立限流）**：仓库域长任务不再与
   API 请求争抢协程预算，池容量独立可配；**失败隔离**：单任务 panic 只记
   日志，进程不受影响。
4. **存储适配**（`storage.go`）：`Store` 的文件布局是控制面与 worker 的
   共享契约（CAS 包体 / 元数据 / revision 目录），迁移按文件清单 + sha256
   对账。

## 可执行架构测试（`boundary_test.go`）

用 go/parser 固化 `domain.go` 声明的边界规则，违规测试红：

- **依赖方向**：仓库域禁止 import 传输层 / gen / cmd（领域不感知协议）；
- **跨域白名单**：其它业务子域 import 仓库域仅允许 `internal/app/ai`
  （仓库 AI 分析的只读契约）与 `internal/app/integration`（测试装配）；
- **Worker 执行缝**：`cmd/repository-node` 的本仓 import 只允许仓库域纯
  函数（`WorkerSync` / `WorkerPublish` / `LoadSigner` / `Signer` /
  `NodeFileSpec` / `WorkerSpec` / `NewStore` / `Store`）与 model，不触
  dao / 传输层；对仓库域的符号引用逐一过白名单；
- **传输接入面**：HTTP parity 只经 `Default()` 单例与导出结构体接入。

## Worker 契约（cmd/repository-node）

- 鉴权：节点 token（注册/enroll 时由控制面签发，一次性令牌兑换），请求头
  `X-Repository-Node-Token`；
- 拉取：`POST /api/v1/repository-node/tasks/claim`（带 node_id，批量 ≤3）；
- 续租：执行期间每 2 分钟 `POST /api/v1/repository-node/tasks/:id/heartbeat`
  （避免 10 分钟租约被 reaper 回收后重复执行）；
- 提交：`POST /api/v1/repository-node/tasks/:id/commit`（status =
  success/failed/canceled + result JSON；控制面按任务类型把结果落库：
  sync → 包索引整体替换、publish → revision + 签名信息、distribute →
  分发状态、migrate → 文件计数）；
- 心跳：`POST /api/v1/repository-node/heartbeat`（节点在线状态）；
- 控制面侧 reaper：租约过期任务自动回队（`RunNodeTaskReaper`），节点
  5 分钟无心跳标记离线。

## 并发回归测试（验收第 4 条）

- `TestSyncRemoteConcurrentEnqueue`：8 个并发 `SyncRemote` 恰好 1 个入队
  成功，其余全部 409（standalone 锁模式保证确定性；database 租约模式的
  冲突/接管语义由 `locks_test.go` 覆盖），队列中仅一条 pending 任务；
- `TestLocalExecutorBounded` / `TestLocalExecutorPanicIsolation` /
  `TestTriggerSyncAsyncExecutorBusy`：本地执行池的有界性、panic 隔离与
  池满 429；
- 远程 worker 全链路（入队 → claim → commit → 结果落库）的回归在
  `internal/app/integration/node_task_test.go`（sync / publish /
  distribute / migrate 四类任务 + 取消后不可领取 + 失败重试回队）。

## 新增配置

| 变量 | 缺省 | 说明 |
|---|---|---|
| `REPOSITORY_LOCAL_WORKERS` | 2 | 本地长任务执行池并发上限（独立限流；池满 429） |

## 已知差距（诚实记录）

- 本地存储模式的长任务仍在 API 进程内执行（部署形态不变是本单的显式
  约束）；彻底出进程需把本地仓库也建模为一个 remote 节点跑 worker，
  属部署迁移而非代码边界问题。
- 跨域白名单中的 `internal/app/ai` 仍直接依赖仓库域导出类型（只读契约）；
  若仓库域独立成 module，需把 `View` 等只读视图上移到共享契约包。
- repository_node_tasks 的 `HasActive` 去重是 check-then-create，理论上
  存在 TOCTOU 窗口；实际由编排入口先持仓库级互斥租约闭环（并发回归测试
  验证 8 并发只入队 1 条）。
