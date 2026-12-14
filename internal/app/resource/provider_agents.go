// provider_agents.go 内置 Provider「agents」：既有 agent 资产清单 →
// linux.host 统一资源（issue #7 验收「至少一个真实可用 Provider」）。
//
// 这是拉取/轮询语义的第一个真实实现：资产清单由 agent 注册/心跳/清单上报
// 维护（控制面既有主链路），Provider 不引入同步任务——资源随清单实时新鲜；
// 需要显式同步任务的云/K8s Provider（凭据引用 + Task Domain 生命周期）见
// docs/RESOURCE_PROVIDERS.md 的接缝决策。
package resource

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ProviderSourceInventory 资产来源标签（agent 清单维护的资产）。
const ProviderSourceInventory = "inventory"

// AgentsProviderName agents Provider 的注册键。
const AgentsProviderName = "agents"

// agentsProvider 把 agents 表（既有资产清单）归一化为 linux.host。
//
// dao 按调用点惰性构造（构造是纯 db.GetDB() 引用，零开销）：注册表是进程
// 级单例，而全局 DB 句柄在测试/引导期会被整体重建——缓存的 repo 会持有
// 旧句柄（app/services 文档里记过的「实例分裂」同款问题）。
type agentsProvider struct{}

// NewAgentsProvider 构造 agents Provider（services.Init 装配内置实例）。
func NewAgentsProvider() Provider {
	return &agentsProvider{}
}

func (p *agentsProvider) Name() string   { return AgentsProviderName }
func (p *agentsProvider) Source() string { return ProviderSourceInventory }

func (p *agentsProvider) Kinds() []string {
	return []string{KindLinuxHost}
}

// Capability agents 的能力声明：只做 agents 表的 DB 读（ListScoped /
// GetByUUID），无写操作、无特权调用——结构性只读、低风险、按
// Capability Contract §3.3「只读能力可直连」不需审批。
// 取值须与契约 §9 登记表一致（manage-service#59 判据 2）。
func (p *agentsProvider) Capability() Capability {
	return Capability{
		ReadOnly:         true,
		RiskLevel:        RiskLow,
		ApprovalRequired: BoolPtr(false),
	}
}

// List 项目可见性内（scope.ProjectIDs）的 agent → linux.host 快照
// （单条 ListScoped 查询；空 scope = 系统侧全量，均有界）。
func (p *agentsProvider) List(ctx context.Context, scope Scope) ([]*Resource, error) {
	all := len(scope.ProjectIDs) == 0
	rows, _, err := dao.NewAgentRepository().ListScoped(ctx, 1, maxProviderSnapshot,
		dao.AgentFilter{}, scope.ProjectIDs, all)
	if err != nil {
		return nil, err
	}
	return p.mapAgents(scope.Kind, rows...), nil
}

// Get 按稳定 resource_id 取单个（uuid 主形态 + 数字桥接形态，与 Resolve
// 同口径）；scope 内不可见返回 nil（存在性不泄露，与 #6 一致）。
func (p *agentsProvider) Get(ctx context.Context, scope Scope, id string) (*Resource, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil
	}
	agents := dao.NewAgentRepository()
	agent, err := agents.GetByUUID(ctx, id)
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		// 桥接形态：数字 id / agent-<id>。
		raw := strings.TrimPrefix(id, "agent-")
		numeric, parseErr := strconv.ParseUint(raw, 10, 64)
		if parseErr != nil || numeric == 0 {
			return nil, nil
		}
		agent, err = agents.GetByID(ctx, numeric)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, nil
			}
			return nil, err
		}
	}
	if !scopeAllows(scope, agent.ProjectID) {
		return nil, nil
	}
	if scope.Kind != "" && scope.Kind != KindLinuxHost {
		return nil, nil
	}
	return agentResource(agent), nil
}

// scopeAllows 项目可见性判断（空 scope = 不限，仅系统侧）。
func scopeAllows(scope Scope, projectID uint64) bool {
	if len(scope.ProjectIDs) == 0 {
		return true
	}
	for _, id := range scope.ProjectIDs {
		if id == projectID {
			return true
		}
	}
	return false
}

// mapAgents 归一化 + kind 过滤 + 来源标签。
func (p *agentsProvider) mapAgents(kind string, rows ...*model.Agent) []*Resource {
	if kind != "" && kind != KindLinuxHost {
		return nil
	}
	out := make([]*Resource, 0, len(rows))
	for _, agent := range rows {
		out = append(out, agentResource(agent))
	}
	return out
}

// agentResource agent 行 → 统一资源视图（uuid 缺失的脏数据降级为数字桥接
// id，与 AgentRef 同口径，保证引用恒非空）。
func agentResource(agent *model.Agent) *Resource {
	res := toResource(agent)
	res.Source = ProviderSourceInventory
	if res.ID == "" {
		res.ID = legacyBridgeID(agent.ID)
	}
	return res
}
