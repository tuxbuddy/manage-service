package model

import "time"

// ApprovalCredential 高危动作的一次性审批凭证（manage-service#48，
// capability-contract「一次性凭证绑定 params 哈希」）：
//
//   - 签发（Grant）时绑定 (action, target, 执行参数哈希, 过期时刻)；
//   - 执行（Create）时原子消费：WHERE token_hash AND consumed_at IS NULL
//     的单行 UPDATE 保证同一凭证至多消费一次；
//   - 重放（二次使用）、换参数（哈希不符）、过期、目标不符一律拒绝——
//     审批载体从布尔位升级为可校验、可过期、不可重放的凭证。
//
// 库内只存 token 的 SHA-256（hex）：库泄露 ≠ 凭证泄露；原文仅在签发
// 响应中返回一次。
type ApprovalCredential struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// TokenHash 凭证随机串的 SHA-256 hex（唯一索引，消费按此定位）。
	TokenHash string `gorm:"size:64;not null;uniqueIndex" json:"-"`
	// Action 审批覆盖的动作（稳定枚举，如 diagnosis.create）。
	Action string `gorm:"size:64;not null;index" json:"action"`
	// 目标绑定：项目 / 节点 / 模板——换目标即拒。
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	AgentID   uint64 `gorm:"not null" json:"agent_id"`
	Template  string `gorm:"size:32;not null" json:"template"`
	// ParamsHash 执行参数哈希（duration_sec + params 的规范化 SHA-256）：
	// 凭证被用于不同参数时校验失败（判据 1）。
	ParamsHash string `gorm:"size:64;not null" json:"params_hash"`
	RiskLevel  string `gorm:"size:16;not null;default:low" json:"risk_level"`
	// 签发人（审计回链：凭证是谁批的，与执行人解耦）。
	GrantedByID   uint64 `json:"granted_by_id"`
	GrantedByName string `gorm:"size:64" json:"granted_by_name"`
	// ExpiresAt 有效期：过期凭证不可消费（惰性判定，无需后台清扫）。
	ExpiresAt  time.Time  `gorm:"not null;index" json:"expires_at"`
	CreatedAt  time.Time  `json:"created_at"`
	ConsumedAt *time.Time `json:"consumed_at,omitempty"`
	// ConsumedByTaskID 消费产生的任务 ID（审批 → 执行的审计回链）。
	ConsumedByTaskID uint64 `json:"consumed_by_task_id,omitempty"`
}
