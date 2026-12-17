package model

import "time"

// RelayNode 是一个由控制台管理、下发到指定 agent 的中继节点配置（r31）。
//
// 一个 agent 至多承载一个中继节点（对应 manage-agent 的 relay daemon 插件）；
// 全局 node_id 唯一——层级前缀唯一决定路由归属与父子关系。
// 结构化配置（links/expose/ingress/limits/tls）以 JSON 列落库，下发时由
// app/relay 渲染成 relay 插件清单 YAML（plugin_action configure）。
type RelayNode struct {
	ID        uint64 `gorm:"primaryKey" json:"id"`
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	AgentID   uint64 `gorm:"not null;uniqueIndex" json:"agent_id"`
	Name      string `gorm:"size:128;not null" json:"name"`
	// NodeID 是层级前缀（如 /dc1/zone-b/relay-c），唯一。
	NodeID string `gorm:"size:255;not null;uniqueIndex" json:"node_id"`
	// Enabled 是节点开关（默认 false：默认关，显式开启才下发启用）。
	Enabled bool   `gorm:"not null;default:false" json:"enabled"`
	Listen  string `gorm:"size:128" json:"listen"`
	// LinksJSON/ExposeJSON/IngressJSON/LimitsJSON/TLSJSON 是结构化配置 JSON。
	LinksJSON     string `gorm:"column:links_json;type:text" json:"-"`
	ExposeJSON    string `gorm:"column:expose_json;type:text" json:"-"`
	IngressJSON   string `gorm:"column:ingress_json;type:text" json:"-"`
	LimitsJSON    string `gorm:"column:limits_json;type:text" json:"-"`
	TLSJSON       string `gorm:"column:tls_json;type:text" json:"-"`
	TelemetryJSON string `gorm:"column:telemetry_json;type:text" json:"-"`
	E2EJSON       string `gorm:"column:e2e_json;type:text" json:"-"`
	HAJSON        string `gorm:"column:ha_json;type:text" json:"-"`
	// LastApplyTaskID / LastAppliedAt 记录最近一次下发到节点的运维任务。
	LastApplyTaskID uint64     `gorm:"not null;default:0" json:"last_apply_task_id"`
	LastAppliedAt   *time.Time `json:"last_applied_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// TableName 指定中继节点配置表名。
func (RelayNode) TableName() string { return "relay_nodes" }
