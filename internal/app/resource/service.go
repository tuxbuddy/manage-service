// Package resource 是通用资源标识层（Resource Contract，issue #6）：
// 以稳定 resource_id 作为节点/集群等资产的跨域主引用，IP 降级为属性。
//
// 设计取向（务实落地）：
//   - linux.host 的稳定 id 直接复用 agents.agent_uuid（/etc/machine-id 或
//     DMI uuid，重复注册幂等）——不新造 ID 体系；
//   - 数字 agent 主键只作为**桥接**形态接受（legacy 调用方迁移期可继续用
//     数字 id 解析），视图里始终输出 uuid 形态的 resource_id；
//   - kind 注册表是扩展点：k8s.node / container.instance 等在对应资产
//     数据（集群节点清单、容器元数据）落地后注册 resolver 即可接入，
//     无需改动调用方；
//   - 解析带项目可见性（非本项目的资源按不存在处理，避免存在性泄露）。
//
// 迁移路径见 docs/RESOURCE_CONTRACT.md。
package resource

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gorm.io/gorm"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Kind 资源种类（issue #6 的 kind 渐进扩展清单的当前落地面）。
const (
	// KindLinuxHost 受管物理/虚拟主机（当前全部 agent 资产）。
	KindLinuxHost = "linux.host"
	// KindK8sNode K8s 节点（resolver 待集群节点清单落地后注册）。
	KindK8sNode = "k8s.node"
	// KindContainerInstance 容器实例（resolver 待容器元数据落地）。
	KindContainerInstance = "container.instance"
)

// Ref 是稳定资源引用（可嵌入任务/事件/审计）。
type Ref struct {
	Kind string `json:"kind"`
	// ID 稳定标识：linux.host = agent_uuid；不含 IP。
	ID string `json:"id"`
}

// String 便于日志/审计输出。
func (r Ref) String() string { return r.Kind + "/" + r.ID }

// Resource 是解析后的资源视图（IP 只是属性之一）。
type Resource struct {
	Kind string `json:"kind"`
	// ID 稳定资源标识（agent uuid）。
	ID string `json:"id"`
	// AgentID 数字主键（桥接用；IP 变更与重复 IP 场景下仍能唯一定位）。
	AgentID   uint64 `json:"agent_id,omitempty"`
	ProjectID uint64 `json:"project_id"`
	ClusterID uint64 `json:"cluster_id"`
	Hostname  string `json:"hostname,omitempty"`
	// IP 是资源属性（可作为查询条件），不再承担主标识职责。
	IP     string            `json:"ip,omitempty"`
	MAC    string            `json:"mac,omitempty"`
	Arch   string            `json:"arch,omitempty"`
	OS     string            `json:"os,omitempty"`
	Status string            `json:"status,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	// Source 资产来源标签（provider 溯源：inventory / 未来云与 K8s 源，
	// issue #7）。
	Source string `json:"source,omitempty"`
}

// Service 资源解析服务（issue #6 解析 + issue #7 Provider 列举）。
type Service struct {
	agents   *dao.AgentRepository
	projects *projectsvc.Service
	// registry Provider 注册表（缺省进程单例；测试可注入独立实例）。
	registry *Registry
}

func NewService() *Service {
	return &Service{agents: dao.NewAgentRepository(), projects: projectsvc.NewService(),
		registry: defaultRegistry}
}

// AgentRef 由 agent 行推导稳定引用（uuid 缺失的脏数据降级为数字桥接 id，
// 保证引用恒非空）。
func AgentRef(agent *model.Agent) Ref {
	if agent == nil {
		return Ref{}
	}
	id := agent.AgentUUID
	if id == "" {
		id = legacyBridgeID(agent.ID)
	}
	return Ref{Kind: KindLinuxHost, ID: id}
}

// legacyBridgeID 数字主键的桥接形态（前缀避免与 uuid 歧义）。
func legacyBridgeID(agentID uint64) string {
	return "agent-" + strconv.FormatUint(agentID, 10)
}

// Resolve 按 resource_id 解析资源（项目可见性内）。
//
// 接受三种形态：
//   - agent_uuid（稳定主形态）；
//   - 数字 id / "agent-<id>"（迁移期桥接，legacy 调用方逐步切换）；
//   - K8s 资源稳定 id（Node uid / k8snode- 桥接 / container- 复合 id，
//     manage-service#40：k8s.node 与 container.instance 接入同一解析面）。
func (s *Service) Resolve(ctx context.Context, operator *model.User, resourceID string,
) (*Resource, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return nil, apperrors.BadRequest("resource_id is required")
	}
	agent, err := s.lookupAgent(ctx, resourceID)
	if err != nil {
		// agent 形态未命中（NotFound）→ 按 K8s 资源 id 兜底解析；其余
		// 错误（DB 等）原样上抛。
		if apperrors.GetErrorCode(err) != apperrors.CodeNotFound {
			return nil, err
		}
		res, kerr := s.resolveK8s(ctx, operator, resourceID)
		if kerr == nil {
			return res, nil
		}
		if apperrors.GetErrorCode(kerr) != apperrors.CodeNotFound {
			return nil, kerr
		}
		// 其它已注册 Provider 兜底（如外部 CMDB 只读 Provider）。
		if ids, perr := s.visibleProjectIDs(ctx, operator); perr == nil {
			scope := Scope{ProjectIDs: ids}
			for _, p := range s.registry.All() {
				if p.Name() == AgentsProviderName || p.Name() == K8sProviderName {
					continue
				}
				res, gerr := p.Get(ctx, scope, resourceID)
				if gerr == nil && visibleResource(p, scope, res) {
					return res, nil
				}
			}
		}
		return nil, kerr
	}
	// 可见性：资源必须落在调用方可见的项目里；不可见按不存在处理。
	if _, err := s.projects.Get(ctx, operator, agent.ProjectID); err != nil {
		return nil, apperrors.NotFound("resource not found")
	}
	return toResource(agent), nil
}

// resolveK8s K8s 资源解析（agent 形态未命中时的兜底）：先按资源行的
// 主机归属做项目可见性裁决，再归一化为统一 Resource 视图。
func (s *Service) resolveK8s(ctx context.Context, operator *model.User,
	resourceID string,
) (*Resource, error) {
	row, err := dao.NewK8sResourceRepository().GetByResourceID(ctx, resourceID, nil)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if row == nil {
		return nil, apperrors.NotFound("resource not found")
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, apperrors.NotFound("resource not found")
	}
	return k8sResource(row), nil
}

// ResolveAgentByRef 把稳定引用解析回 agent 行（控制面内部桥接点：
// 任务/事件持有 resource_id 时反查资产）。visibility 已由调用方把关。
func (s *Service) ResolveAgentByRef(ctx context.Context, ref Ref) (*model.Agent, error) {
	return s.lookupAgent(ctx, ref.ID)
}

func (s *Service) lookupAgent(ctx context.Context, resourceID string) (*model.Agent, error) {
	notFound := func() error { return apperrors.NotFound("resource not found") }
	// 稳定主形态：agent_uuid 精确匹配。
	agent, err := s.agents.GetByUUID(ctx, resourceID)
	if err == nil {
		return agent, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	// 桥接形态：数字 id（含 "agent-<id>" 前缀形态）。
	raw := strings.TrimPrefix(resourceID, "agent-")
	if id, parseErr := strconv.ParseUint(raw, 10, 64); parseErr == nil && id > 0 {
		agent, err := s.agents.GetByID(ctx, id)
		if err == nil {
			return agent, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
	}
	return nil, notFound()
}

func toResource(agent *model.Agent) *Resource {
	labels := map[string]string{}
	if agent.Arch != "" {
		labels["arch"] = agent.Arch
	}
	if agent.OSFamily != "" {
		labels["os.family"] = agent.OSFamily
	}
	if agent.OSVersionID != "" {
		labels["os.version_id"] = agent.OSVersionID
	}
	if agent.ServerSubType != "" {
		labels["server.sub_type"] = agent.ServerSubType
	}
	if agent.SN != "" {
		labels["sn"] = agent.SN
	}
	return &Resource{
		Kind: KindLinuxHost, ID: agent.AgentUUID,
		AgentID: agent.ID, ProjectID: agent.ProjectID, ClusterID: agent.ClusterID,
		Hostname: agent.Hostname, IP: agent.IP, MAC: agent.MAC,
		Arch: agent.Arch, OS: agent.OSKernel, Status: agent.Status, Labels: labels,
		// Source 溯源：agent 资产清单维护的资产（issue #7 Provider 机制）。
		Source: ProviderSourceInventory,
	}
}

// ---- Provider 列举面（issue #7） ----

// listPageSizeMax 项目可见性枚举的分页上限（与 project 服务同口径）。
const listPageSizeMax = 100

// ListResources 跨 Provider 的统一资源列表：按操作者可见性圈定项目集合，
// 迭代注册表拉取各 Provider 归一化快照，跨源归并排序后内存分页。
//
// 过滤参数：kind（#6 kind 注册表取值）/ source（Provider 注册键）。
func (s *Service) ListResources(ctx context.Context, operator *model.User,
	page, pageSize int, kind, source string,
) ([]*Resource, int64, int, int, error) {
	if operator == nil {
		return nil, 0, 0, 0, apperrors.Unauthorized("login required")
	}
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	projectIDs, err := s.visibleProjectIDs(ctx, operator)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	scope := Scope{Kind: strings.TrimSpace(kind), ProjectIDs: projectIDs}
	providers := s.registry.All()
	if wanted := strings.TrimSpace(source); wanted != "" {
		p, ok := s.registry.Lookup(wanted)
		if !ok {
			return nil, 0, page, pageSize, apperrors.NotFound(
				fmt.Sprintf("resource provider %q is not registered", wanted))
		}
		providers = []Provider{p}
	}
	merged := []*Resource{}
	for _, provider := range providers {
		rows, err := provider.List(ctx, scope)
		if err != nil {
			// 单 Provider 失败不拖垮整表：跳过并继续（控制台可见其余源）。
			continue
		}
		for _, row := range rows {
			if visibleResource(provider, scope, row) {
				merged = append(merged, row)
			}
		}
	}
	sortResources(merged)
	total := int64(len(merged))
	start := (page - 1) * pageSize
	if start > len(merged) {
		start = len(merged)
	}
	end := start + pageSize
	if end > len(merged) {
		end = len(merged)
	}
	return merged[start:end], total, page, pageSize, nil
}

// 在聚合边界再次核对归属，确保跨来源分页和单项查询使用相同范围。
func visibleResource(p Provider, scope Scope, row *Resource) bool {
	if row == nil {
		return false
	}
	if row.ProjectID == 0 {
		return p.Name() == CMDBProviderName
	}
	return scopeAllows(scope, row.ProjectID)
}

// visibleProjectIDs 操作者可见的项目 id 集合（超管 = 全部；普通用户 =
// 所属项目）。项目数超分页上限时逐页穷举（控制面项目量级远小于资产量级）。
func (s *Service) visibleProjectIDs(ctx context.Context, operator *model.User) ([]uint64, error) {
	// nil 表示系统任务。即使没有成员关系，用户范围也必须与其区分。
	ids := []uint64{}
	for page := 1; page <= 100; page++ {
		views, _, _, pageSize, err := s.projects.List(ctx, operator, page, listPageSizeMax, "")
		if err != nil {
			return nil, err
		}
		for _, view := range views {
			ids = append(ids, view.ID)
		}
		if len(views) < pageSize {
			return ids, nil
		}
	}
	return ids, nil
}

// Providers 返回注册表快照（控制台 Provider 目录：名字 / 来源 / kinds /
// 能力声明）。read_only / risk_level / approval_required 三项全部取自
// Provider 自己的 Capability 声明——注册期已校验完整合法，此处不推导、
// 不补默认值（manage-service#59 判据 3）。
//
// 字段语义（Capability Contract §3.3：三者共同决定调用路径）：
//   - read_only 由 Provider 契约结构性保证（只有 List / Get，HTTP 面无对应
//     写路由——写操作面不存在，manage-service#40 判据 3）；
//   - risk_level + approval_required 供消费方（ai-service）决定是否走工具
//     确认流，不再硬编码。
func (s *Service) Providers() []map[string]any {
	out := []map[string]any{}
	for _, p := range s.registry.All() {
		// 注册期已校验：ReadOnly=true、RiskLevel ∈ low|medium|high、
		// ApprovalRequired 非 nil，故此处可直接解引用。
		decl := p.Capability()
		out = append(out, map[string]any{
			"name": p.Name(), "source": p.Source(), "kinds": p.Kinds(),
			"read_only":         decl.ReadOnly,
			"risk_level":        decl.RiskLevel,
			"approval_required": *decl.ApprovalRequired,
		})
	}
	return out
}
