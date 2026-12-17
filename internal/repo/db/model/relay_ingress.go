package model

import "time"

// RelayIngressConfig 是 manage-service 内置中继入口（manage-service#83）的项目级配置。
//
// 每个项目至多一条配置；入口节点由 manage-service 进程内启动（RELAY_INGRESS_ENABLED
// 总开关），保存后热重载，无需重启 service。LinksJSON/TLSJSON 以 JSON 落库。
type RelayIngressConfig struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	ProjectID uint64    `gorm:"not null;uniqueIndex" json:"project_id"`
	Enabled   bool      `gorm:"not null;default:false" json:"enabled"`
	NodeID    string    `gorm:"size:255;not null" json:"node_id"`
	Listen    string    `gorm:"size:128" json:"listen"`
	LinksJSON string    `gorm:"column:links_json;type:text" json:"-"`
	TLSJSON   string    `gorm:"column:tls_json;type:text" json:"-"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName 指定内置中继入口配置表名。
func (RelayIngressConfig) TableName() string { return "relay_ingress_configs" }
