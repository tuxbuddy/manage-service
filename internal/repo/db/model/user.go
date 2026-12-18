// Package model 定义数据库模型。
package model

import "time"

// 用户状态。
const (
	UserStatusDisabled int8 = 0
	UserStatusActive   int8 = 1
)

// 项目成员角色。
const (
	ProjectRoleAdmin  = "admin"
	ProjectRoleMember = "member"
)

// User 控制台用户。
type User struct {
	ID           uint64 `gorm:"primaryKey" json:"id"`
	Username     string `gorm:"uniqueIndex;size:64;not null" json:"username"`
	PasswordHash string `gorm:"size:255;not null" json:"-"`
	Email        string `gorm:"size:255" json:"email"`
	DisplayName  string `gorm:"size:128" json:"display_name"`
	IsSuperAdmin bool   `gorm:"not null;default:false" json:"is_super_admin"`
	Status       int8   `gorm:"not null;default:1" json:"status"`
	// OIDCIssuer / OIDCSub 统一身份绑定（OIDC Core §5.7）：身份主键是
	// (iss, sub)——不同 issuer 下的同一 sub（zeus 为十进制用户 ID）可能是
	// 完全不同的账号。未绑定账号两列均为 NULL；联合唯一索引防并发双绑。
	OIDCIssuer *string   `gorm:"size:255;column:oidc_issuer;uniqueIndex:uk_user_oidc_identity,priority:1" json:"oidc_issuer,omitempty"`
	OIDCSub    *string   `gorm:"size:255;column:oidc_sub;uniqueIndex:uk_user_oidc_identity,priority:2" json:"oidc_sub,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (User) TableName() string {
	return "users"
}

// Project 项目：多租户隔离的最小单元，成员通过 ProjectMember 授权访问。
type Project struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	Name         string    `gorm:"size:256;not null;uniqueIndex:uk_project_display_name" json:"name"`
	EnName       string    `gorm:"size:256;index" json:"en_name"`
	Organization string    `gorm:"size:256" json:"organization"`
	Description  string    `gorm:"size:512" json:"description"`
	OwnerID      uint64    `gorm:"not null;index" json:"owner_id"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (Project) TableName() string {
	return "projects"
}

// ProjectMember 项目成员与角色；同一用户在同一项目内唯一。
type ProjectMember struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	ProjectID uint64    `gorm:"not null;uniqueIndex:uk_project_user" json:"project_id"`
	UserID    uint64    `gorm:"not null;uniqueIndex:uk_project_user;index" json:"user_id"`
	Role      string    `gorm:"size:16;not null" json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

func (ProjectMember) TableName() string {
	return "project_members"
}
