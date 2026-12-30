package model

import "time"

// 审计动作类型（粗粒度：浏览/读/写；业务语义见 SemanticAction）。
const (
	AuditActionBrowse = "browse"
	AuditActionRead   = "read"
	AuditActionWrite  = "write"
)

// 审计主体类型（issue #33：区分人机身份，供平台侧对账与策略）。
const (
	// ActorTypeUser 控制台人类用户。
	ActorTypeUser = "user"
	// ActorTypeService 服务身份：agent 上报、服务账号、跨服务调用。
	ActorTypeService = "service"
	// ActorTypeSystem 系统动作：调度器、告警联动等进程内自动决策。
	ActorTypeSystem = "system"
)

// AuditLog 操作/浏览日志。
//
// issue #33 扩展（新列由 AutoMigrate 增量补齐；历史行新列为空，不回填）：
//   - request_id：与平台侧 trace 打通的请求标识——HTTP 面取 X-Request-Id
//     或 trace_id，系统动作（无请求上下文）由 Record 兜底生成，行行可用；
//   - actor_type / actor_id：人机身份（user/service/system）；服务身份记
//     服务标识（agent:12 / alert-evaluator），不再伪装成 UserID=0 的假人；
//   - semantic_action：业务语义动作（command.run / certificate.revoke…），
//     高危动作可枚举查询；
//   - detail：结构化 JSON，保留 human 可读字段（机器侧可解析）。
type AuditLog struct {
	// A private per-row key for retrying ambiguous commits. Old rows and old
	// writers leave it NULL. It is never an API field or a deduplication key
	// for separate actions on one request.
	WriteKey     *string `gorm:"size:32;uniqueIndex:uidx_audit_logs_write_key" json:"-"`
	ID           uint64  `gorm:"primaryKey" json:"id"`
	UserID       uint64  `gorm:"not null;default:0;index" json:"user_id"`
	Username     string  `gorm:"size:64;index" json:"username"`
	Action       string  `gorm:"size:16;not null;index" json:"action"`
	Method       string  `gorm:"size:8" json:"method"`
	Path         string  `gorm:"size:512;index" json:"path"`
	ModuleID     string  `gorm:"size:64" json:"module_id"`
	ResourceType string  `gorm:"size:64" json:"resource_type"`
	ResourceID   string  `gorm:"size:64" json:"resource_id"`
	Status       int     `json:"status"`
	IP           string  `gorm:"size:64" json:"ip"`
	// RemoteAddr 是 TCP 对端地址（host 部分，manage-service#64 期望 2）：
	// 与 IP（经可信代理裁决后的来源）并排留档——直连场景两者相同；经可信
	// 代理时 IP 是转发链解析值、RemoteAddr 是最后一跳代理地址，来源可回溯
	// 到代理链。列表 API 原样透出。
	RemoteAddr string `gorm:"size:64" json:"remote_addr"`
	// ForwardedFor 原样保留请求携带的 X-Forwarded-For 头（manage-service#64）：
	// IP 列取可信解析结果（可信代理网段外恒为 TCP 对端地址），转发链单独
	// 留档——「直连地址 / 网关转发链」区分展示，伪造行为可事后比对发现。
	ForwardedFor string `gorm:"size:256" json:"forwarded_for"`
	UserAgent    string `gorm:"size:512" json:"user_agent"`
	Detail       string `gorm:"type:text" json:"detail"`
	// RequestID 请求标识（issue #33）：HTTP 面 = X-Request-Id 或 trace_id
	// （与平台 trace 打通）；系统动作由 Record 兜底生成，保证行行可用。
	RequestID string `gorm:"size:64;index" json:"request_id"`
	// ActorType 主体类型 user / service / system（ActorType* 常量）。
	ActorType string `gorm:"size:16;index" json:"actor_type"`
	// ActorID 主体标识：user 主体为用户 ID；service/system 主体为服务标识
	// （agent:12 / alert-evaluator / scheduler）。
	ActorID string `gorm:"size:64;index" json:"actor_id"`
	// SemanticAction 业务语义动作（NormalizeSemanticAction 归一后落库）。
	SemanticAction string    `gorm:"size:64;index" json:"semantic_action"`
	CreatedAt      time.Time `gorm:"index" json:"created_at"`
}

func (AuditLog) TableName() string { return "audit_logs" }

// UserPermission 预留细粒度权限：path 为菜单/路由路径，actions 为逗号分隔动作。
// 超级管理员与项目角色仍走内置规则，此表用于覆盖式授权。
type UserPermission struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	UserID    uint64    `gorm:"not null;uniqueIndex:uk_user_permission" json:"user_id"`
	Path      string    `gorm:"size:255;not null;uniqueIndex:uk_user_permission" json:"path"`
	Actions   string    `gorm:"size:255" json:"actions"`
	CreatedAt time.Time `json:"created_at"`
}

func (UserPermission) TableName() string { return "user_permissions" }
