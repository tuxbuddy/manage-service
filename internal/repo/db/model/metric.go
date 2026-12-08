package model

import "time"

// MetricSample 是节点指标采样点。
// 当前用数据库承载，便于单机/小规模部署；大规模场景可平滑替换为 ClickHouse。
type MetricSample struct {
	ID      uint64    `gorm:"primaryKey" json:"id"`
	AgentID uint64    `gorm:"not null;index:idx_metric_agent_name_ts,priority:1" json:"agent_id"`
	Metric  string    `gorm:"size:64;not null;index:idx_metric_agent_name_ts,priority:2" json:"metric"`
	Value   float64   `gorm:"not null" json:"value"`
	Tags    string    `gorm:"size:512" json:"tags"`
	TS      time.Time `gorm:"not null;index:idx_metric_agent_name_ts,priority:3;index" json:"ts"`
}

func (MetricSample) TableName() string { return "metric_samples" }
