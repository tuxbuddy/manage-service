// domain.go 仓库域模块边界契约（issue #11：仓库域与控制面解耦）。
//
// 本文件是 internal/app/repository 作为**独立领域模块**的边界声明，
// 与 docs/REPOSITORY_DOMAIN.md 配套；boundary_test.go 用 go/parser 把下述
// 规则固化为可执行架构测试，违规当场红。
//
// ## 边界规则（架构测试强制）
//
//  1. 依赖方向：本域（internal/app/repository）禁止 import 传输层
//     （internal/transport/*）、IDL 生成层（gen/*）与二进制入口（cmd/*）
//     ——领域不感知协议与部署形态。
//  2. 跨域隔离：其它业务子域（internal/app/<domain>）默认禁止 import
//     本域；白名单仅两个——internal/app/ai（仓库 AI 分析的**只读契约**：
//     经导出方法 Default().Get / *View 读仓库与包索引）与
//     internal/app/integration（集成测试装配，非生产子域）。其余子域需要
//     仓库数据时走仓库域对外契约（读接口），不进入内部类型。
//  3. 传输层接入面：HTTP parity / mirror / gen handler 只允许经本域**导出
//     符号**（Default() *Service、输入/视图结构体）调用，与规则 1 对称。
//  4. Worker 接入面：cmd/repository-node（独立 worker 进程）只依赖执行缝
//     ——WorkerSync / WorkerPublish / LoadSigner / Signer / NodeFileSpec /
//     WorkerSpec 等纯函数与纯数据结构，不触库（不 import dao）、不触传输层
//     （boundary_test.go 断言其本仓 import 集）。
//
// ## 端口与适配器
//
//   - 控制面互斥：locks.go 的 lockRepo（数据库租约 + fencing token，可切
//     standalone 模式）——长任务编排（sync/publish/migrate/distribute）在
//     触发前必须持有租约，写入收尾前 Validate，旧持有者的迟到写入被拒；
//   - 节点任务队列：node_tasks.go（repository_node_tasks 持久化队列 +
//     10 分钟租约 + 心跳续租 + reaper 回队）——远程执行的标准端口；
//   - 本地执行池：executor.go（LocalExecutor 有界并发 + panic 隔离）——
//     本地存储仓库长任务的执行端口（独立限流，池满 429）；
//   - 存储适配：storage.go Store（CAS 落盘 / 元数据 / 下载），worker 与
//     控制面共用同一文件布局，迁移（migrate）按文件清单对账。
//
// ## 为什么是单模块内的领域模块，而不是独立 go module
//
// 决策记录（评审结论，详见 docs/REPOSITORY_DOMAIN.md）：拆独立 module 会
// 引入跨模块版本对齐、共享 model/dao 的复制或再抽包，当前收益（编译隔离）
// 远小于成本；本域与控制面共享 deployment（本地存储模式同进程），单模块
// 内以「边界契约 + 架构测试 + Worker 二进制」达成解耦目标。接口缝已按
// 端口化组织（互斥 / 队列 / 执行池 / 存储均收口为单一文件），未来需要
// 独立 module 时按文件机械搬移即可。
package repository

// 域边界声明使用占位常量，保证本文件在无声明时仍有包级符号（纯文档文件）。
const domainBoundaryVersion = 1
