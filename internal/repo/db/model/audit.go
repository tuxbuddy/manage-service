package model

import "time"

// 审计动作类型。
const (
	AuditActionBrowse = "browse"
	AuditActionRead   = "read"
	AuditActionWrite  = "write"
)

// AuditLog 操作/浏览日志。
type AuditLog struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	UserID       uint64    `gorm:"not null;default:0;index" json:"user_id"`
	Username     string    `gorm:"size:64;index" json:"username"`
	Action       string    `gorm:"size:16;not null;index" json:"action"`
	Method       string    `gorm:"size:8" json:"method"`
	Path         string    `gorm:"size:512;index" json:"path"`
	ModuleID     string    `gorm:"size:64" json:"module_id"`
	ResourceType string    `gorm:"size:64" json:"resource_type"`
	ResourceID   string    `gorm:"size:64" json:"resource_id"`
	Status       int       `json:"status"`
	IP           string    `gorm:"size:64" json:"ip"`
	UserAgent    string    `gorm:"size:512" json:"user_agent"`
	Detail       string    `gorm:"type:text" json:"detail"`
	CreatedAt    time.Time `gorm:"index" json:"created_at"`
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
