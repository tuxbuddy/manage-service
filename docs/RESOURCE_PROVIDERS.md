# 资源 Provider 扩展机制（issue #7）

- 更新日期：2026-12-13
- 相关：本仓 #6（Resource Contract，kind 注册表与稳定 resource_id）、#3
  （统一 Task Domain，同步任务生命周期）、评审结论「不新建独立仓，以
  Provider 扩展机制纳入现有控制面」
- 代码落点：`internal/app/resource/provider.go`（契约 + 注册表 + 注册钩子）、
  `provider_agents.go`（内置 inventory Provider）、`service.go`
  （`ListResources` 跨源列举）、`internal/transport/http/parity/resources.go`
  （REST）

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
    ProjectIDs []uint64 // 调用方已裁决的项目可见性（空 = 系统侧不限）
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
| GET | `/api/v1/resource-providers` | Provider 目录（注册表快照：名字 / 来源 / kinds） |
| GET | `/api/v1/resources/:resource_id` | 单资源解析（issue #6 原有） |

## 接缝决策：K8s / 云平台 Provider（诚实记录，暂不落地）

验收第 1 条要求「至少一个 K8s Provider 可发现并归一化」；当前以
**inventory Provider 优先落地**（零新依赖、即刻可用），K8s / 云 Provider
是已定义的接缝，**暂不实现的原因与触发条件**：

- **依赖成本**：client-go 及其传递依赖约 10MB+（k8s.io/* 全家桶），云厂
  SDK 同量级；在第一个真实 K8s/云集成需求落地前引入，属为接缝预付成本。
- **凭据形态未定**：in-cluster ServiceAccount 还是 kubeconfig Secret 引用，
  取决于部署形态（manage-service 是否跑在目标集群内），需与 #2 HA 部署
  模式一起决策。
- **同步任务生命周期**：云/K8s Provider 的周期同步应复用统一 Task Domain
  （#3：pending/leased/running/succeeded/failed/canceled/unknown + 审计），
  语义已对齐；具体任务的触发策略（全量/增量、频率、失败重试）待真实
  Provider 的 API 配额与规模特性确定后实现。

**触发条件（满足任一即实现对应 Provider）**：
1. 出现第一个真实的 K8s 集群纳管需求（含 cluster/节点清单展示）；
2. 控制面需要跨云资产聚合视图（云主机/对象存储）；
3. 资产清单需要容器维度（container.instance kind）且 agent 侧无法覆盖。

实现路径已铺好：实现 `Provider` 接口 → `RegisterProvider` 注册 → 新增
kind 在 #6 注册表登记 → 列表 API 自动纳入。`k8s.node` 解析器（#6）随
K8s Provider 落地同步注册。

## 测试

`internal/app/resource/provider_test.go`：注册表契约（冲突拒绝 / 确定性
遍历 / 幂等内置装配）、agents Provider 归一化（uuid / 桥接 id / 来源标签 /
kind 过滤 / 项目可见性 / 脏数据兜底）、跨 Provider 列表（跨源归并排序 /
越权资源隐藏 / source 过滤 / 单源故障跳过 / 未知 source 404）。
