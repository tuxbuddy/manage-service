package model

import "time"

// AgentCertificate 记录为 agent 签发的客户端证书，用于封禁时吊销并生成 CRL。
type AgentCertificate struct {
	ID           uint64     `gorm:"primaryKey" json:"id"`
	AgentID      uint64     `gorm:"not null;index" json:"agent_id"`
	SerialNumber string     `gorm:"size:64;not null;uniqueIndex" json:"serial_number"`
	NotBefore    time.Time  `json:"not_before"`
	NotAfter     time.Time  `json:"not_after"`
	RevokedAt    *time.Time `gorm:"index" json:"revoked_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
}

func (AgentCertificate) TableName() string { return "agent_certificates" }
