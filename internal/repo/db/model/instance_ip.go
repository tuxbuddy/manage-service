package model

import "time"

// InstanceIPMapping 实例的多个 IP 映射。
type InstanceIPMapping struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	AgentID   uint64    `gorm:"not null;index" json:"agent_id"`
	IP        string    `gorm:"size:64;not null;index" json:"ip"`
	IsPrimary bool      `gorm:"not null;default:false" json:"is_primary"`
	CreatedAt time.Time `json:"created_at"`
}

func (InstanceIPMapping) TableName() string { return "instance_ip_mappings" }
