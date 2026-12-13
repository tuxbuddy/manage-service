package model

import "time"

// AgentSelfUpdateEvent agent 自助升级（self-update）事件上报
// （manage-agent#38 M4：journal 事件落控制面）。
//
// 事件契约与 manage-agent internal/selfupdate/journal.go 的 Event 逐字段对齐；
// event_id 是 agent 侧算出的幂等键（sha256 前 16 位），同 agent 重复上报去重。
type AgentSelfUpdateEvent struct {
	ID      uint64 `gorm:"primaryKey" json:"id"`
	EventID string `gorm:"size:32;not null;uniqueIndex:uk_agent_selfupdate_event" json:"event_id"`
	AgentID uint64 `gorm:"not null;uniqueIndex:uk_agent_selfupdate_event;index" json:"agent_id"`
	Event   string `gorm:"size:32;not null;index" json:"event"`
	FromVer string `gorm:"size:64" json:"from_version"`
	ToVer   string `gorm:"size:64" json:"to_version"`
	SHA256  string `gorm:"size:64" json:"sha256"`
	KeyID   string `gorm:"size:64" json:"key_id"`
	Channel string `gorm:"size:16" json:"channel"`
	Detail  string `gorm:"type:text" json:"detail"`
	// EventTS 事件发生时间（agent 侧 journal 时间戳，补报时原样保留）。
	EventTS time.Time `gorm:"index" json:"event_ts"`
	// ReceivedAt 控制面入账时间（补报场景与 EventTS 的差值即离线时长）。
	ReceivedAt time.Time `json:"received_at"`
}

// TableName 表名。
func (AgentSelfUpdateEvent) TableName() string { return "agent_selfupdate_events" }
