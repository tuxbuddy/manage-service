package model

import "time"

// RelayACLRule 是项目维度的中继访问控制规则（manage-service#82）。
//
// 匹配语义：source_prefix 匹配 OPEN 的 origin 节点 ID（层级前缀），
// target_prefix 匹配 target 节点 ID，services 为空表示任意服务；
// deny 规则优先于 allow，ACL 开启时无匹配规则默认拒绝。
type RelayACLRule struct {
	ID           uint64 `gorm:"primaryKey" json:"id"`
	ProjectID    uint64 `gorm:"not null;index" json:"project_id"`
	SourcePrefix string `gorm:"size:255;not null" json:"source_prefix"`
	TargetPrefix string `gorm:"size:255;not null" json:"target_prefix"`
	// ServicesJSON 是服务名数组 JSON（空数组 = 任意服务）。
	ServicesJSON string `gorm:"column:services_json;type:text" json:"-"`
	// Action 是 allow 或 deny。
	Action    string    `gorm:"size:16;not null" json:"action"`
	Enabled   bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName 指定中继 ACL 规则表名。
func (RelayACLRule) TableName() string { return "relay_acl_rules" }
