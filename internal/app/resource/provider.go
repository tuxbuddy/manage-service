// provider.go 资源 Provider 扩展机制（issue #7）：把外部资产源（云平台 /
// K8s / 既有 agent 资产清单）归一化为统一 Resource Contract（issue #6）。
//
// 设计取向（务实落地，决策记录见 docs/RESOURCE_PROVIDERS.md）：
//   - Provider 接口是**拉取（List/Get）+ 轮询语义**的快照契约：控制面按需
//     拉取快照，不做长连接 watch（watch 语义留给具体 Provider 内部实现，
//     接口面保持可同步测试）；
//   - 归一化输出是 resource.Resource / resource.Ref，kind 复用 #6 的 kind
//     注册表（linux.host / k8s.node / container.instance 渐进扩展）；
//   - 凭据管理遵循「引用而非存储」：Provider 配置只允许 Secret 引用
//     （SecretRef 字符串），控制面不落明文凭据；
//   - 注册走 Registry 注册钩子（RegisterProvider / init 自注册），新增
//     Provider 不修改控制面主链路（listing API 迭代注册表）；
//   - 首个内置 Provider 是 inventory（既有 agent 资产清单 → linux.host，
//     provider_agents.go）；K8s / 云平台 Provider 是已声明的接缝
//     （client-go/云 SDK 依赖决策见 docs/RESOURCE_PROVIDERS.md）。
package resource

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

// maxProviderSnapshot 单次 Provider 快照的资源上限（有界拉取；超出截断，
// 规模上限内的控制面资产量级为千级，快照 + 内存分页开销可忽略）。
const maxProviderSnapshot = 5000

// Provider 资源提供方接口（issue #7）。
type Provider interface {
	// Name 提供方注册键（资源列表 API 的 ?source= 过滤值）。
	Name() string
	// Source 资产来源标签（写入 Resource.Source 的溯源值）。
	Source() string
	// Kinds 该提供方产出的资源 kind 集合（#6 kind 注册表的扩展点）。
	Kinds() []string
	// List 返回当前资产快照（归一化）。scope 携带调用方已裁决的可见性
	// （项目 id 集合，空 = 不限）与 kind 过滤（空 = 全部）；Provider 必须
	// 只返回 scope 内的资源。快照有界（maxProviderSnapshot）。
	List(ctx context.Context, scope Scope) ([]*Resource, error)
	// Get 按稳定 resource_id 取单个资源；不存在返回 nil（不视为错误）。
	Get(ctx context.Context, scope Scope, id string) (*Resource, error)
}

// Scope 一次 Provider 调用的查询范围。
type Scope struct {
	// Kind 资源 kind 过滤（空 = 全部）。
	Kind string
	// ProjectIDs 调用方可见的项目 id 集合（已按操作者可见性裁决）；
	// 空 = 不限（仅系统侧调用允许）。
	ProjectIDs []uint64
}

// Registry Provider 注册表（并发安全；进程内单例 defaultRegistry）。
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
	// order 注册顺序（确定性的遍历序，便于测试与稳定输出）。
	order []string
}

// NewRegistry 构造空注册表（测试隔离用）。
func NewRegistry() *Registry {
	return &Registry{providers: map[string]Provider{}}
}

// Register 注册 Provider：名字冲突或 nil 返回错误（注册钩子的失败要显式
// 暴露，不允许静默覆盖）。
func (r *Registry) Register(p Provider) error {
	if p == nil {
		return fmt.Errorf("register provider: nil provider")
	}
	if p.Name() == "" {
		return fmt.Errorf("register provider: name is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[p.Name()]; exists {
		return fmt.Errorf("register provider: %q already registered", p.Name())
	}
	r.providers[p.Name()] = p
	r.order = append(r.order, p.Name())
	return nil
}

// MustRegister 注册失败 panic（内置 Provider 装配期使用：装配错误当场暴露）。
func (r *Registry) MustRegister(p Provider) {
	if err := r.Register(p); err != nil {
		panic(err)
	}
}

// Lookup 按名字查找。
func (r *Registry) Lookup(name string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// All 返回全部 Provider（按注册顺序；确定性）。
func (r *Registry) All() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Provider, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.providers[name])
	}
	return out
}

// Names 返回全部注册键（按注册顺序）。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string{}, r.order...)
}

// defaultRegistry 进程内单例注册表（bootstrap / services.Init 装配内置
// Provider；外部 Provider 经 RegisterProvider 注册钩子接入）。
var defaultRegistry = NewRegistry()

// RegisterProvider 包级注册钩子：新 Provider 在自己的包 init / 装配点调用，
// 控制面主链路（listing API / Resolve）零改动。
func RegisterProvider(p Provider) error {
	return defaultRegistry.Register(p)
}

// RegisterBuiltinProviders 装配内置 Provider（幂等：进程内重复 Init 不
// 重复注册；测试装配与生产 bootstrap 共用）。
func RegisterBuiltinProviders() {
	if _, ok := defaultRegistry.Lookup(AgentsProviderName); ok {
		return
	}
	defaultRegistry.MustRegister(NewAgentsProvider())
	// k8s Provider（manage-service#40）：数据由 agent 节点侧只读采集，
	// 控制面无凭据；幂等检查按主键 agents 覆盖整个装配（两个内置一起注册）。
	if _, ok := defaultRegistry.Lookup(K8sProviderName); ok {
		return
	}
	defaultRegistry.MustRegister(NewK8sProvider())
}

// sortResources 稳定排序（kind + id），跨 Provider 归并后输出顺序确定。
func sortResources(rows []*Resource) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Kind != rows[j].Kind {
			return rows[i].Kind < rows[j].Kind
		}
		return rows[i].ID < rows[j].ID
	})
}
