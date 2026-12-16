package model

import "time"

// RelayCertificate 记录控制面为中继节点签发的 mTLS 证书（manage-service#81）。
//
// 证书 CN=relay:<node_id>，SAN URI=relay://<node_id>（并含节点可达地址的
// IP/DNS SAN 供标准 TLS 主机名校验）。私钥只通过 agent 专用取证书接口下发，
// 不出现在任何控制台 API 或运维任务载荷中（json:"-"）。
type RelayCertificate struct {
	ID           uint64 `gorm:"primaryKey" json:"id"`
	RelayNodeID  uint64 `gorm:"not null;index" json:"relay_node_id"`
	AgentID      uint64 `gorm:"not null;index" json:"agent_id"`
	NodeID       string `gorm:"size:255;not null;index" json:"node_id"`
	SerialNumber string `gorm:"size:64;not null;uniqueIndex" json:"serial_number"`
	// Fingerprint 是证书 DER 的 SHA-256 十六进制指纹（页面展示/排障）。
	Fingerprint string     `gorm:"size:128;not null" json:"fingerprint"`
	CertPEM     string     `gorm:"type:text;not null" json:"-"`
	KeyPEM      string     `gorm:"type:text;not null" json:"-"`
	NotBefore   time.Time  `json:"not_before"`
	NotAfter    time.Time  `json:"not_after"`
	RevokedAt   *time.Time `gorm:"index" json:"revoked_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

func (RelayCertificate) TableName() string { return "relay_certificates" }
