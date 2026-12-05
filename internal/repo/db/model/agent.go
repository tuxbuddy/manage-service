// Package model 定义数据库模型。
package model

import "time"

// 资产准入状态，与 TMS asset-manager 的语义保持一致：
//   - allowed：允许注册、心跳；
//   - blocked：拒绝注册与心跳，控制面恒显示离线。
const (
	AgentStatusAllowed = "allowed"
	AgentStatusBlocked = "blocked"
)

// 在线状态（由服务端按 last_seen_at 推导，不落库）。
const (
	AgentOnline  = "online"
	AgentOffline = "offline"
)

// Agent 是受管节点的资产记录。
//
// 身份选择：agent_uuid（来自 agent 的 /etc/machine-id 或 DMI uuid）是主身份，
// 重复注册按 uuid 幂等更新；mac 只做辅助索引。若同一 mac 已属于另一个 uuid，
// 注册会返回冲突，避免同一台机器出现两条资产。
type Agent struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	AgentUUID    string    `gorm:"uniqueIndex;size:64;not null" json:"agent_uuid"`
	Hostname     string    `gorm:"size:128;index" json:"hostname"`
	IP           string    `gorm:"size:64;index" json:"ip"`
	MAC          string    `gorm:"size:64;index" json:"mac"`
	OSName       string    `gorm:"size:128" json:"os_name"`
	OSFamily     string    `gorm:"size:32;index" json:"os_family"`
	OSVersionID  string    `gorm:"size:32" json:"os_version_id"`
	Arch         string    `gorm:"size:32" json:"arch"`
	AgentVersion string    `gorm:"size:64" json:"agent_version"`
	Status       string    `gorm:"size:16;not null;default:allowed;index" json:"status"`
	RegisteredAt time.Time `gorm:"not null" json:"registered_at"`
	LastSeenAt   time.Time `gorm:"not null;index" json:"last_seen_at"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// TableName 固定表名，避免 GORM 复数化规则变化。
func (Agent) TableName() string {
	return "agents"
}
