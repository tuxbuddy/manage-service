// Package k8s 是节点侧 K8s 元数据的控制面入口（manage-service#40）：
//
//   - Ingest：消费 agent 的只读采集快照（POST /agents/:id/k8s-resources，
//     替换语义），校验后按 agent 落 k8s_resources 行；
//   - 凭据边界（判据 2）：入参 DTO 只有资源元数据与状态——**没有、也不
//     接受任何凭据字段**（token / kubeconfig / 证书），控制面因此在类型
//     上就不可能落管理员 kubeconfig；
//   - 读出面在 resource.Provider（k8s Provider，source=k8s，只读）。
package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// KindNode / KindContainer 与 resource.KindK8sNode /
	// KindContainerInstance 同值（避免 resource ↔ k8s 循环引用，常量镜像，
	// 由 resource 包的 Provider 测试对账）。
	KindNode      = "k8s.node"
	KindContainer = "container.instance"

	// maxContainers 单 agent 容器行上限（有界摄入；超出截断并如实计数）。
	maxContainers = 2000
)

// NodeReport 是 k8s.node 的上报视图（无凭据字段——判据 2 的类型保证）。
type NodeReport struct {
	UID            string            `json:"uid,omitempty"`
	Name           string            `json:"name"`
	Labels         map[string]string `json:"labels,omitempty"`
	Phase          string            `json:"phase,omitempty"`
	KubeletVersion string            `json:"kubelet_version,omitempty"`
	Capacity       map[string]string `json:"capacity,omitempty"`
	APIStatus      string            `json:"api_status"`
	APIReason      string            `json:"api_reason,omitempty"`
}

// ContainerReport 是 container.instance 的上报视图（无凭据字段）。
type ContainerReport struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Image     string            `json:"image,omitempty"`
	State     string            `json:"state,omitempty"`
	Namespace string            `json:"namespace,omitempty"`
	PodName   string            `json:"pod_name,omitempty"`
	PodUID    string            `json:"pod_uid,omitempty"`
	SandboxID string            `json:"sandbox_id,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	CreatedAt string            `json:"created_at,omitempty"`
}

// StatusReport 逐项降级状态（结构化 unsupported 的稳定 reason）。
type StatusReport struct {
	ContainersSupported bool   `json:"containers_supported"`
	ContainersReason    string `json:"containers_reason,omitempty"`
	NodeSupported       bool   `json:"node_supported"`
	NodeReason          string `json:"node_reason,omitempty"`
}

// Report 是 agent 上报负载（与 manage-agent k8sreport.Report 同构）。
type Report struct {
	CollectedAt time.Time         `json:"collected_at"`
	Node        *NodeReport       `json:"node,omitempty"`
	Containers  []ContainerReport `json:"containers"`
	Status      StatusReport      `json:"status"`
}

// Service K8s 元数据摄入服务。
type Service struct {
	agents *dao.AgentRepository
	k8s    *dao.K8sResourceRepository
}

func NewService() *Service {
	return &Service{
		agents: dao.NewAgentRepository(),
		k8s:    dao.NewK8sResourceRepository(),
	}
}

// Ingest 替换某 agent 的 K8s 资源快照：agent 必须存在；Node 记录与容器
// 记录各自归一化为稳定 resource_id；空快照 = 清空该 agent 的行。
func (s *Service) Ingest(ctx context.Context, agentID uint64, report Report,
) (int, error) {
	uuid, err := s.agents.AgentUUIDByID(ctx, agentID)
	if err != nil {
		return 0, err // 调用方按 gorm.ErrRecordNotFound 映射 404
	}
	agent := &model.Agent{ID: agentID, AgentUUID: uuid}
	hostRef := agent.AgentUUID
	if hostRef == "" {
		hostRef = fmt.Sprintf("agent-%d", agent.ID)
	}
	now := time.Now().UTC()
	collectedAt := report.CollectedAt
	if collectedAt.IsZero() {
		collectedAt = now
	}
	rows := make([]*model.K8sResource, 0, len(report.Containers)+1)
	if report.Node != nil {
		row := nodeRow(agent, report.Node, now, collectedAt)
		rows = append(rows, row)
	}
	containers := report.Containers
	truncated := false
	if len(containers) > maxContainers {
		containers = containers[:maxContainers]
		truncated = true
	}
	for _, container := range containers {
		if strings.TrimSpace(container.ID) == "" {
			continue // 无稳定身份的容器行不可引用，跳过（不臆造 id）
		}
		rows = append(rows, containerRow(agent, hostRef, container, now, collectedAt))
	}
	if err := s.k8s.ReplaceByAgent(ctx, agentID, rows); err != nil {
		return 0, err
	}
	if truncated {
		return maxContainers, nil
	}
	return len(rows), nil
}

// nodeRow k8s.node 行：稳定 id = Node uid（缺失 = k8snode-<host> 桥接）。
func nodeRow(agent *model.Agent, node *NodeReport,
	now, collectedAt time.Time,
) *model.K8sResource {
	uid := strings.TrimSpace(node.UID)
	resourceID := uid
	if resourceID == "" {
		resourceID = "k8snode-" + hostRefOf(agent)
	}
	status := node.Phase
	if status == "" || node.APIStatus == "unsupported" {
		// 结构化 unsupported：状态如实标降级，不伪装 Ready。
		status = "unsupported"
	}
	labels := mergeLabels(node.Labels, map[string]string{
		"host_id": hostRefOf(agent),
	})
	if node.KubeletVersion != "" {
		labels["kubelet_version"] = node.KubeletVersion
	}
	if node.APIStatus != "" {
		labels["api_status"] = node.APIStatus
	}
	if node.APIReason != "" {
		labels["api_reason"] = node.APIReason
	}
	for key, value := range node.Capacity {
		labels["capacity."+key] = value
	}
	return &model.K8sResource{
		AgentID: agent.ID, Kind: KindNode,
		ResourceID: resourceID, ResourceUID: uid,
		Name: node.Name, LabelsJSON: marshalLabels(labels),
		Status: status, ReportedAt: now, CollectedAt: collectedAt,
	}
}

// containerRow container.instance 行：稳定 id = container-<host>-<cid>。
func containerRow(agent *model.Agent, hostRef string, container ContainerReport,
	now, collectedAt time.Time,
) *model.K8sResource {
	labels := mergeLabels(container.Labels, map[string]string{
		"host_id": hostRef,
		"image":   container.Image,
	})
	if container.PodName != "" {
		labels["pod.name"] = container.PodName
	}
	if container.PodUID != "" {
		labels["pod.uid"] = container.PodUID
	}
	if container.Namespace != "" {
		labels["namespace"] = container.Namespace
	}
	if container.SandboxID != "" {
		labels["sandbox_id"] = container.SandboxID
	}
	if container.CreatedAt != "" {
		labels["created_at"] = container.CreatedAt
	}
	status := container.State
	if status == "" {
		status = "unknown"
	}
	return &model.K8sResource{
		AgentID: agent.ID, Kind: KindContainer,
		ResourceID:  "container-" + hostRef + "-" + container.ID,
		ResourceUID: container.ID,
		Name:        container.Name,
		Namespace:   container.Namespace,
		LabelsJSON:  marshalLabels(labels),
		Status:      status,
		ReportedAt:  now, CollectedAt: collectedAt,
	}
}

// hostRefOf agent 稳定主机引用（uuid 主形态，脏数据降级桥接形态）。
func hostRefOf(agent *model.Agent) string {
	if agent.AgentUUID != "" {
		return agent.AgentUUID
	}
	return fmt.Sprintf("agent-%d", agent.ID)
}

// mergeLabels 资源自带标签与关联字段合并（关联字段优先，防伪造覆盖）。
func mergeLabels(labels, correlation map[string]string) map[string]string {
	out := make(map[string]string, len(labels)+len(correlation))
	for key, value := range labels {
		out[key] = value
	}
	for key, value := range correlation {
		if value == "" {
			continue
		}
		out[key] = value
	}
	return out
}

// marshalLabels 标签序列化（空 map 输出 "{}"，列形态稳定）。
func marshalLabels(labels map[string]string) string {
	if labels == nil {
		return "{}"
	}
	raw, err := json.Marshal(labels)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// UnmarshalLabels 标签反序列化（Provider 映射与测试共用）。
func UnmarshalLabels(raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}
