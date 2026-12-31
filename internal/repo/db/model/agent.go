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
	ID        uint64 `gorm:"primaryKey" json:"id"`
	AgentUUID string `gorm:"uniqueIndex;size:64;not null" json:"agent_uuid"`
	// 资产归属：0 表示尚未分配到项目，仅超级管理员可管理。
	ProjectID   uint64 `gorm:"not null;default:0;index" json:"project_id"`
	ClusterID   uint64 `gorm:"not null;default:0;index" json:"cluster_id"`
	AssetID     string `gorm:"size:64;index" json:"asset_id"`
	SN          string `gorm:"size:128;index" json:"sn"`
	Hostname    string `gorm:"size:128;index" json:"hostname"`
	IP          string `gorm:"size:64;index" json:"ip"`
	MAC         string `gorm:"size:64;index" json:"mac"`
	OSName      string `gorm:"size:128" json:"os_name"`
	OSFamily    string `gorm:"size:32;index" json:"os_family"`
	OSVersionID string `gorm:"size:32" json:"os_version_id"`
	OSKernel    string `gorm:"size:128" json:"os_kernel"`
	Arch        string `gorm:"size:32" json:"arch"`
	// ServerSubType：physical / virtual / unknown，对齐旧实例列表的“设备类型”。
	ServerSubType string `gorm:"size:32" json:"server_sub_type"`
	// AgentInstalled=false 表示手工导入、尚未安装 agent 的资产。
	AgentInstalled bool `gorm:"not null" json:"agent_installed"`
	// 主备负责人，对齐旧 sysdiagnose 的实例操作权限模型。
	Maintainer       string `gorm:"size:255" json:"maintainer"`
	MaintainerBak    string `gorm:"size:255" json:"maintainer_bak"`
	CPUCount         int    `json:"cpu_count"`
	MemoryKB         uint64 `json:"memory_kb"`
	DiskKB           uint64 `json:"disk_kb"`
	BusinessLevel1   string `gorm:"size:128" json:"business_level1"`
	BusinessLevel2   string `gorm:"size:128" json:"business_level2"`
	BusinessLevel3   string `gorm:"size:128" json:"business_level3"`
	Department       string `gorm:"size:128" json:"department"`
	Description      string `gorm:"size:512" json:"description"`
	OperationProduct string `gorm:"size:128" json:"operation_product"`
	AgentVersion     string `gorm:"size:64" json:"agent_version"`
	// AuthTokenHash 是注册后签发给 agent 的接入令牌（sha256）；Prefix 便于审计识别。
	AuthTokenHash   string `gorm:"size:64;index" json:"-"`
	AuthTokenPrefix string `gorm:"size:16" json:"auth_token_prefix"`
	// AuthTokenExpiresAt 是接入令牌过期时间（issue #34）：AGENT_TOKEN_TTL_HOURS
	// >0 时新签发/轮换的令牌写入，到期后接入请求 401、需重新注册轮换新令牌；
	// NULL = 不过期（缺省与存量令牌——agent 侧自动轮换未上线前的宽限）。
	AuthTokenExpiresAt *time.Time `gorm:"column:auth_token_expires_at" json:"auth_token_expires_at,omitempty"`
	Status             string     `gorm:"size:16;not null;default:allowed;index" json:"status"`
	RegisteredAt       time.Time  `gorm:"not null" json:"registered_at"`
	// LastSeenAt 即最近一次心跳时间（freshness 口径），每次心跳刷新。
	LastSeenAt time.Time `gorm:"not null;index" json:"last_seen_at"`
	// 最近一次心跳上报的运行时观测块原样 JSON（manage-agent#42/#43 配套）：
	// PersistenceStatsJSON 存 persistence_stats 数组（丢弃/驱逐/降级/水位），
	// EdgeStatusJSON 存 edge 对象（离线窗口起止/本地计划/补发计数）。
	// 每次心跳整体覆盖——块缺席即「最新快照里没有它」，不保留旧值；
	// 字段名以 manage-agent 线上形态为准，控制面原样透传不裁剪。
	PersistenceStatsJSON string `gorm:"column:persistence_stats_json;type:text" json:"-"`
	EdgeStatusJSON       string `gorm:"column:edge_status_json;type:text" json:"-"`
	// TerminalEnabled 心跳上报的终端能力开关（issue #96，字段契约
	// terminal_enabled bool omitempty，manage-agent#115）：NULL = 该 agent
	// 从未上报过（旧版本，创建会话时按 agent_version >= 0.4.0 兜底判定）；
	// true/false = 最近一次心跳的实际 enable_terminal 值。
	TerminalEnabled *bool `gorm:"column:terminal_enabled" json:"-"`
	// FileManagerEnabled 心跳上报的文件管理只读能力位（字段契约
	// file_manager_enabled bool omitempty）：NULL = 该 agent 未上报（旧版本或
	// 未开启 enable_file_manager），一律视为不支持；true/false = 最近一次心跳的实际值。
	FileManagerEnabled *bool     `gorm:"column:file_manager_enabled" json:"-"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// TableName 固定表名，避免 GORM 复数化规则变化。
func (Agent) TableName() string {
	return "agents"
}

// AgentRegisterToken 是一次性注册令牌：只存哈希，明文仅在签发时返回。
type AgentRegisterToken struct {
	ID            uint64     `gorm:"primaryKey" json:"id"`
	TokenHash     string     `gorm:"size:64;not null;uniqueIndex" json:"-"`
	TokenPrefix   string     `gorm:"size:16;not null;index" json:"token_prefix"`
	Description   string     `gorm:"size:255" json:"description"`
	ExpiresAt     time.Time  `gorm:"not null;index" json:"expires_at"`
	UsedAt        *time.Time `json:"used_at,omitempty"`
	UsedByAgentID uint64     `json:"used_by_agent_id"`
	CreatedBy     uint64     `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
}

func (AgentRegisterToken) TableName() string {
	return "agent_register_tokens"
}
