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
	"strconv"
	"strings"

	"gorm.io/gorm"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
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
	AgentID uint64 `json:"agent_id,omitempty"`
	ProjectID uint64 `json:"project_id"`
	ClusterID uint64 `json:"cluster_id"`
	Hostname  string `json:"hostname,omitempty"`
	// IP 是资源属性（可作为查询条件），不再承担主标识职责。
	IP     string `json:"ip,omitempty"`
	MAC    string `json:"mac,omitempty"`
	Arch   string `json:"arch,omitempty"`
	OS     string `json:"os,omitempty"`
	Status string `json:"status,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

// Service 资源解析服务。
type Service struct {
	agents   *dao.AgentRepository
	projects *projectsvc.Service
}

func NewService() *Service {
	return &Service{agents: dao.NewAgentRepository(), projects: projectsvc.NewService()}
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
// 接受两种形态：
//   - agent_uuid（稳定主形态）；
//   - 数字 id / "agent-<id>"（迁移期桥接，legacy 调用方逐步切换）。
func (s *Service) Resolve(ctx context.Context, operator *model.User, resourceID string,
) (*Resource, error) {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return nil, apperrors.BadRequest("resource_id is required")
	}
	agent, err := s.lookupAgent(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	// 可见性：资源必须落在调用方可见的项目里；不可见按不存在处理。
	if _, err := s.projects.Get(ctx, operator, agent.ProjectID); err != nil {
		return nil, apperrors.NotFound("resource not found")
	}
	return toResource(agent), nil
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
	}
}
