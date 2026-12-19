package model

import "time"

// InstancePluginData 保存旧 agent 插件通过 Unix socket / 大数据帧上报的原始指标。
//
// 旧控制面把 PluginData.MetricsData 全量写入 ClickHouse（os_monitor /
// sysinfo_collector），其中既有数值指标，也有 BIOS、内核模块、用户、
// sysctl 等字符串型数据。新控制面保留一张通用表：
//   - NumValue 非空时同时写入 metric_samples，供图表/告警查询；
//   - StrValue 原样保留，供实例详情的硬件/系统信息页签查询。
type InstancePluginData struct {
	ID         uint64    `gorm:"primaryKey" json:"id"`
	AgentID    uint64    `gorm:"not null;index:idx_plugin_data_agent_plugin_ts,priority:1" json:"agent_id"`
	Plugin     string    `gorm:"size:128;not null;index:idx_plugin_data_agent_plugin_ts,priority:2;index" json:"plugin"`
	Version    string    `gorm:"size:64" json:"version"`
	DataType   int       `gorm:"not null;default:1" json:"data_type"`
	GroupName  string    `gorm:"size:255;index:idx_plugin_data_agent_plugin_ts,priority:3" json:"group_name"`
	MetricName string    `gorm:"size:255;not null;index" json:"metric_name"`
	NumValue   *float64  `json:"num_value,omitempty"`
	StrValue   string    `gorm:"type:text" json:"str_value,omitempty"`
	TagsJSON   string    `gorm:"type:text" json:"tags"`
	TS         time.Time `gorm:"not null;index:idx_plugin_data_agent_plugin_ts,priority:4;index" json:"ts"`
	CreatedAt  time.Time `json:"created_at"`
}

func (InstancePluginData) TableName() string { return "instance_plugin_data" }
