package model

import "time"

// RelayOpenEvent 是一条中继 OPEN 审计记录（manage-service#82）。
//
// 由入口中继节点采集并经 agent 插件数据通道批量上报；记录 OPEN 的
// trace_id/origin/target/service/result/duration_ms/bytes 与上报节点。
type RelayOpenEvent struct {
	ID         uint64    `gorm:"primaryKey" json:"id"`
	ProjectID  uint64    `gorm:"not null;index" json:"project_id"`
	AgentID    uint64    `gorm:"not null;index" json:"agent_id"`
	NodeID     string    `gorm:"size:255;not null;index" json:"node_id"`
	TraceID    string    `gorm:"size:64;index" json:"trace_id"`
	Origin     string    `gorm:"size:255;not null" json:"origin"`
	Target     string    `gorm:"size:255;not null" json:"target"`
	Service    string    `gorm:"size:128;not null" json:"service"`
	Result     string    `gorm:"size:32;not null;index" json:"result"`
	DurationMs int64     `gorm:"not null;default:0" json:"duration_ms"`
	Bytes      int64     `gorm:"not null;default:0" json:"bytes"`
	ObservedAt time.Time `gorm:"index" json:"observed_at"`
	CreatedAt  time.Time `json:"created_at"`
}

// TableName 指定中继 OPEN 审计表名。
func (RelayOpenEvent) TableName() string { return "relay_open_events" }
