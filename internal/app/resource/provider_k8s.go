package resource

// provider_k8s.go 内置 Provider「k8s」：节点侧只读采集的 K8s 元数据 →
// Resource Contract 的 k8s.node / container.instance（manage-service#40）。
//
// 架构取向（凭据边界，判据 2）：
//   - 数据由 agent 在节点侧只读采集（本地 CRI socket + 可选 Node API，
//     凭据只在节点侧读取），控制面只存储与归一化——**控制面没有任何
//     K8s 凭据、不落管理员 kubeconfig、也不持有 kubeconfig 引用**；
//   - 本 Provider 只读：接口面只有 List / Get（Provider 契约结构性无写
//     方法），HTTP 面无任何 k8s 写路由（判据 3：写操作面不存在）；
//   - source = k8s（注册键同名），与 inventory（agents → linux.host）
//     并列，列表 API `?source=k8s` / `?kind=k8s.node` 直接可用。

import (
	"context"
	"strings"

	"github.com/tuxbuddy/manage-service/internal/app/k8s"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// ProviderSourceK8s 资产来源标签（节点侧只读采集的 K8s 元数据）。
const ProviderSourceK8s = "k8s"

// K8sProviderName k8s Provider 的注册键。
const K8sProviderName = "k8s"

// k8sProvider 把 agent 上报的 K8s 资源行归一化为 k8s.node /
// container.instance（数据新鲜度 = agent 上报周期，随行带 collected_at）。
type k8sProvider struct{}

// NewK8sProvider 构造 k8s Provider（services.Init 装配内置实例）。
func NewK8sProvider() Provider {
	return &k8sProvider{}
}

func (p *k8sProvider) Name() string   { return K8sProviderName }
func (p *k8sProvider) Source() string { return ProviderSourceK8s }

func (p *k8sProvider) Kinds() []string {
	return []string{KindK8sNode, KindContainerInstance}
}

// Capability k8s 的能力声明：只读 K8s 元数据（节点侧采集、控制面零凭据，
// Provider 契约只有 List / Get，HTTP 面无 k8s 写路由）——结构性只读、
// 低风险、可直连。取值须与 Capability Contract §9.1 登记表一致
// （manage-service#59 判据 2）。
func (p *k8sProvider) Capability() Capability {
	return Capability{
		ReadOnly:         true,
		RiskLevel:        RiskLow,
		ApprovalRequired: BoolPtr(false),
	}
}

// List 范围内 K8s 资源快照（kind 过滤透传；空 scope = 系统侧全量，有界）。
func (p *k8sProvider) List(ctx context.Context, scope Scope) ([]*Resource, error) {
	if scope.noProjects() {
		return nil, nil
	}
	rows, err := dao.NewK8sResourceRepository().ListScoped(ctx,
		scope.ProjectIDs, kindFilter(scope.Kind), maxProviderSnapshot)
	if err != nil {
		return nil, err
	}
	out := make([]*Resource, 0, len(rows))
	for _, row := range rows {
		out = append(out, k8sResource(row))
	}
	return out, nil
}

// Get 按稳定 resource_id 取单个（Node uid / k8snode- 桥接 / container- 复合
// id）；scope 内不可见返回 nil（存在性不泄露，与 #6 一致）。
func (p *k8sProvider) Get(ctx context.Context, scope Scope, id string) (*Resource, error) {
	id = strings.TrimSpace(id)
	if id == "" || scope.noProjects() {
		return nil, nil
	}
	// 非本 Provider 的 id 形态直接不认（linux.host 的 uuid 不会命中 k8s 行）。
	if scope.Kind != "" && scope.Kind != KindK8sNode &&
		scope.Kind != KindContainerInstance {
		return nil, nil
	}
	row, err := dao.NewK8sResourceRepository().GetByResourceID(ctx, id,
		scope.ProjectIDs)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	if scope.Kind != "" && row.Kind != scope.Kind {
		return nil, nil
	}
	return k8sResource(row), nil
}

// kindFilter scope.Kind → k8s 表的 kind 过滤（其余 kind = 空结果）。
func kindFilter(kind string) string {
	switch kind {
	case "":
		return ""
	case KindK8sNode, KindContainerInstance:
		return kind
	default:
		return "\x00impossible-kind\x00" // 不存在的 kind：空结果而非全量
	}
}

// k8sResource 行 → 统一资源视图（标签携带关联链：host_id / pod.* /
// namespace / image / capacity.* —— Cluster UID / Node UID / Pod UID /
// Container ID / Host ID 的统一关联在 labels 内闭合）。
func k8sResource(row *dao.K8sResourceRow) *Resource {
	labels := k8s.UnmarshalLabels(row.LabelsJSON)
	// k8s.node 的 hostname = Node 名；容器取所属主机名（join 带出）。
	hostname := row.Name
	if row.Kind == k8s.KindContainer {
		hostname = row.AgentHostname
	}
	return &Resource{
		Kind: row.Kind, ID: row.ResourceID,
		AgentID: row.AgentID,
		// 项目/集群归属由 agents join 带出（见 dao.k8sScopedSelect）。
		ProjectID: row.ProjectID, ClusterID: row.ClusterID,
		Hostname: hostname,
		IP:       row.AgentIP, Arch: row.AgentArch, OS: row.AgentOS,
		Status: row.Status, Labels: labels,
		Source: ProviderSourceK8s,
	}
}
