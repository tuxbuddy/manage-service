package model

import "time"

// K8sResource 节点侧上报的 K8s 元数据资源行（manage-service#40）。
//
// 数据流：agent 只读采集（本地 CRI socket + 可选 Node API，凭据只在节点
// 侧读取）→ POST /agents/:id/k8s-resources 替换语义落库 → k8s Provider
// 归一化为 Resource Contract 的 k8s.node / container.instance。
//
// 行内**没有任何凭据字段**（token / kubeconfig / 证书都不进控制面——
// 判据 2「控制面不落管理员 kubeconfig」在存储层的保证）。
type K8sResource struct {
	ID      uint64 `gorm:"primaryKey" json:"id"`
	AgentID uint64 `gorm:"not null;index" json:"agent_id"`
	// Kind ∈ k8s.node / container.instance（#6 kind 注册表）。
	Kind string `gorm:"size:32;not null;index" json:"kind"`
	// ResourceID 控制面计算的稳定资源 id：
	//   k8s.node = Node uid（缺失时 k8snode-<agent_uuid> 桥接）；
	//   container.instance = container-<agent_uuid>-<container_id>。
	ResourceID string `gorm:"size:128;not null;uniqueIndex" json:"resource_id"`
	// ResourceUID 原始 K8s 身份（Node uid / CRI container id），只读观测。
	ResourceUID string `gorm:"size:128" json:"resource_uid"`
	// Name 资源名（Node 名 / 容器名）；Namespace 仅容器有。
	Name      string `gorm:"size:253" json:"name"`
	Namespace string `gorm:"size:253" json:"namespace"`
	// LabelsJSON 资源标签与关联链（k8s labels + pod/namespace/image/host_id
	// 等关联字段，键集见 resource.Provider_k8s 映射注释）。
	LabelsJSON string `gorm:"type:text" json:"-"`
	// Status 资源状态（Node phase / 容器 state；unsupported = 结构化降级）。
	Status string `gorm:"size:32" json:"status"`
	// ReportedAt 控制面接收时刻；CollectedAt 节点侧采集时刻（新鲜度可观测）。
	ReportedAt  time.Time `json:"reported_at"`
	CollectedAt time.Time `json:"collected_at"`
}
