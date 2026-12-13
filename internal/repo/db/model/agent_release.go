package model

import "time"

// AgentSelfUpdateEvent 是 agent 自助升级（self-update）通道上报的事件。
//
// 事件契约见 manage-agent 规格 §9.2：(agent_id, event_id) 唯一 ——
// event_id 由 agent 侧按「版本+摘要+事件名+时间戳」派生，重复上报天然幂等。
type AgentSelfUpdateEvent struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;uniqueIndex:idx_agent_selfupdate_event" json:"agent_id"`
	EventID     string    `gorm:"size:64;not null;uniqueIndex:idx_agent_selfupdate_event" json:"event_id"`
	TS          time.Time `gorm:"index" json:"ts"`
	Event       string    `gorm:"size:32;not null;index" json:"event"`
	FromVersion string    `gorm:"size:64" json:"from_version,omitempty"`
	ToVersion   string    `gorm:"size:64" json:"to_version,omitempty"`
	SHA256      string    `gorm:"size:64" json:"sha256,omitempty"`
	KeyID       string    `gorm:"size:32" json:"key_id,omitempty"`
	Channel     string    `gorm:"size:16" json:"channel,omitempty"`
	Detail      string    `gorm:"type:text" json:"detail,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// TableName 固定表名，避免 GORM 复数化规则变化。
func (AgentSelfUpdateEvent) TableName() string { return "agent_self_update_events" }
