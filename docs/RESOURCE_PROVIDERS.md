# 资源 Provider 扩展机制（issue #7）

- 更新日期：2026-12-14
- 相关：本仓 #6（Resource Contract，kind 注册表与稳定 resource_id）、#3
  （统一 Task Domain，同步任务生命周期）、#40（只读 K8s Provider）、
  评审结论「不新建独立仓，以 Provider 扩展机制纳入现有控制面」
- 代码落点：`internal/app/resource/provider.go`（契约 + 注册表 + 注册钩子）、
  `provider_agents.go`（内置 inventory Provider）、`provider_k8s.go`
  （内置 k8s Provider，#40）、`internal/app/k8s`（agent 上报摄入）、
  `service.go`（`ListResources` 跨源列举）、
  `internal/transport/http/parity/resources.go`（REST）

## Provider 契约

```go
type Provider interface {
    Name() string                                    // 注册键（?source= 过滤值）
    Source() string                                  // 资产来源标签（Resource.Source 溯源）
    Kinds() []string                                 // 产出 kind（#6 kind 注册表扩展点）
    List(ctx, Scope) ([]*Resource, error)            // 快照拉取（轮询语义，有界 5000）
    Get(ctx, Scope, id) (*Resource, error)           // 稳定 id 单查（不存在 = nil）
}
type Scope struct {
    Kind       string   // kind 过滤
    ProjectIDs []uint64 // nil 表示系统内部全量查询，非 nil 空切片表示没有可见项目
}
```

- **归一化输出**：统一 `resource.Resource` / `resource.Ref`（#6 契约），
  IP 只是属性、uuid 是主标识；kind 注册表按 #6 渐进扩展
  （`linux.host` / `k8s.node` / `container.instance`）。
- **拉取 + 轮询语义**：控制面按需拉取快照（单次有界 5000 条，跨源归并
  排序后内存分页），接口面不做长连接 watch——watch 留给具体 Provider
  内部实现，保持契约可同步测试。
- **凭据引用而非存储**：Provider 配置只允许 Secret 引用（引用串），控制面
  不落明文凭据；云/K8s Provider 落地时按此约束接入凭据管理。
- **单 Provider 故障不拖垮整表**：列表迭代注册表时单源失败跳过（控制台
  可见其余源），不因一个云账号失效拖垮资产管理页。

## 注册机制（验收第 2 条：新 Provider 不改控制面主链路）

- 进程内单例 `Registry`（并发安全、注册序确定、名字冲突显式拒绝）；
- 内置装配：`services.Init` → `resource.RegisterBuiltinProviders()`
  （幂等）；
- 新 Provider 的接入点只有一处——在自己的包 init / 装配点调用
  `resource.RegisterProvider(p)`（或独立 Registry 注入测试），listing API
  与 Resolve 主链路零改动。

## 内置 Provider：inventory（agent 资产清单）

首个真实 Provider，既有资产即刻可用：

- **映射**：`agents` 表 → `linux.host` 资源；稳定 id = `agent_uuid`
  （uuid 缺失的脏数据降级 `agent-<id>` 桥接形态，与 #6 Resolve 同口径）；
  labels 携带 arch / os.family / os.version_id / sn 等资产元信息；
- **source** = `inventory`（注册键 = `agents`）；
- **可见性**：Provider 只返回 Scope 内项目资源（存在性不泄露，与 #6
  一致）；普通用户列表 = 所属项目并集，超管 = 全部；
- **实时新鲜**：资产由 agent 注册 / 心跳 / 清单上报既有主链路维护，
  Provider 轮询即读最新清单，无需独立同步任务。

## REST

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/resources` | 跨 Provider 资源列表（`?kind=&source=&page=&page_size=`，项目可见性内） |
| GET | `/api/v1/resource-providers` | Provider 目录（注册表快照：名字 / 来源 / kinds / 能力声明 `read_only`·`risk_level`·`approval_required`） |
| GET | `/api/v1/resources/:resource_id` | 单资源解析（issue #6 原有） |

## 内置 Provider：k8s（节点侧只读采集，issue #40）

**架构取向：agent 侧采集，控制面零凭据**（判据「凭据只在节点/采集侧
使用，控制面不落管理员 kubeconfig」）：

- **数据流**：agent 在节点侧只读采集（本地 CRI socket 列举容器/pod；
  可选 Node API 读取 Node 对象，Bearer token 来自节点侧凭据文件）→
  `POST /api/v1/agents/:agent_id/k8s-resources`（替换语义，X-Agent-Token
  鉴权）→ `k8s_resources` 表 → k8s Provider 归一化产出；
- **凭据边界（判据 2）**：控制面**没有任何 K8s 凭据、不存 kubeconfig、
  连凭据引用都不存**——摄入 DTO 与表结构在类型上就没有凭据字段
  （`internal/app/k8s` 测试断言序列化无 token/credential/kubeconfig 键）；
  节点凭据（ServiceAccount token 文件）只在节点侧读取、请求发出即弃；
- **产出 kind**：`k8s.node`（稳定 id = Node uid，缺失时
  `k8snode-<agent_uuid>` 桥接）与 `container.instance`（稳定 id =
  `container-<agent_uuid>-<container_id>`）；关联链
  `host_id / pod.uid / pod.name / namespace / image / capacity.*` 全部在
  labels 内闭合（Cluster/Node/Pod/Container/Host 关联）；
- **只读（判据 3）**：Provider 契约只有 `List / Get`（结构性无写方法），
  `/resource-providers` 目录逐条带 `read_only: true` 声明；HTTP 面唯一
  写入口是 agent 摄入端点，控制台无任何 k8s 写路由（routeinv 清单门禁）；
- **结构化降级**：无 CRI socket → `containers_reason=cri_socket_not_found`；
  Node API 未配置/失败 → `node_api_status=unsupported + reason`——不静默
  缺席，`k8s.node` 行照常产出（状态标 unsupported）；
- **注册**：`services.Init` → `resource.RegisterBuiltinProviders()`
  （与 agents 一起幂等装配）；source=`k8s`，列表 API `?source=k8s`、
  `?kind=k8s.node|container.instance` 直接可用；`GET /resources/:id`
  同样接受 Node uid 与 container 复合 id（Resolve 兜底解析）。

### 云 Provider 接缝（仍未落地，诚实记录）

云厂商 SDK 依赖与凭据形态（Secret 引用）待第一个跨云聚合需求再实现；
触发条件不变：控制面需要跨云资产聚合视图（云主机/对象存储）。实现路径
同上：实现 `Provider` 接口 → `RegisterProvider` 注册 → 列表 API 自动纳入。

## 测试

`internal/app/resource/provider_test.go`：注册表契约（冲突拒绝 / 确定性
遍历 / 幂等内置装配）、agents Provider 归一化（uuid / 桥接 id / 来源标签 /
kind 过滤 / 项目可见性 / 脏数据兜底）、跨 Provider 列表（跨源归并排序 /
越权资源隐藏 / source 过滤 / 单源故障跳过 / 未知 source 404）；
`provider_k8s_test.go`（#40）：上报快照 → 双 kind 产出 → 统一列表 / 稳定
id 解析 / scope 与 kind 过滤 / 只读声明 / 输出无凭据字段；
`internal/app/k8s/service_test.go`：替换语义 / 桥接 id / 结构化 unsupported /
入参与落库行无凭据字段。

## 外部 CMDB 只读 Provider（cmdb，2026-12-27）

- 注册条件：环境变量 EXTERNAL_CMDB_URL 非空即注册（Provider 名 cmdb，Source external_cmdb，kind 默认 cmdb.ci）；EXTERNAL_CMDB_TOKEN 作为 Bearer 头，EXTERNAL_CMDB_TIMEOUT_SEC 缺省 5 秒。
- 外部契约：GET EXTERNAL_CMDB_URL 返回 {"items":[{"id","name","ip","status","project_id","kind","attributes"}]} 或直接数组；attributes 会扁平化成 labels。
- 可见性：显式指定 `project_id=0` 的条目对所有登录用户只读。正数只对该项目成员和可查看项目的管理员可见。缺失或为 `null` 的条目不进入用户列表或详情。Provider 只读、低风险、无需审批；失败只影响本 Provider（列表迭代跳过，单资源解析回落 404）。
- 查询：GET /api/v1/resources?source=cmdb；GET /api/v1/resource-providers 可见其能力声明；GET /api/v1/resources/cmdb-<external id> 走 Resolve 的 Provider 兜底。
