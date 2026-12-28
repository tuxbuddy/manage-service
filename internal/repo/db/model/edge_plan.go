package model

import "time"

// EdgePlanRun 保存旧版 Agent 离线计划的原始观测时间和实际收件时间。
// 同一上报收到应答前可能重放多次。原文可能含主机快照，不进入告警、通知或 AI。
type EdgePlanRun struct {
	ID           uint64    `gorm:"primaryKey" json:"-"`
	ReplayKey    string    `gorm:"size:64;not null;uniqueIndex" json:"-"`
	ProjectID    uint64    `gorm:"not null;index:idx_edge_window,priority:1" json:"-"`
	AgentID      uint64    `gorm:"not null;index:idx_edge_window,priority:2;index" json:"-"`
	ResourceHash string    `gorm:"size:64;not null" json:"-"`
	Plan         string    `gorm:"size:112;not null" json:"plan"`
	Kind         string    `gorm:"size:24;not null" json:"kind"`
	OK           bool      `gorm:"not null" json:"ok"`
	Truncated    bool      `gorm:"not null" json:"truncated"`
	ObservedAt   time.Time `gorm:"not null;index:idx_edge_window,priority:3" json:"observed_at"`
	ReceivedAt   time.Time `gorm:"not null;index" json:"received_at"`
	Payload      []byte    `gorm:"size:524288;not null" json:"-"`
}

func (EdgePlanRun) TableName() string { return "edge_plan_runs" }
