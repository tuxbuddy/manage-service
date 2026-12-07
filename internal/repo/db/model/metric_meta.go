package model

import "time"

// MetricDescription 是指标元数据（旧 metrics_description 对齐）。
type MetricDescription struct {
	ID            uint64    `gorm:"primaryKey" json:"id"`
	PluginName    string    `gorm:"size:256;not null;uniqueIndex:uk_metric_plugin_name,priority:1" json:"plugin_name"`
	GroupName     string    `gorm:"size:256" json:"group_name"`
	GroupChName   string    `gorm:"size:256" json:"group_ch_name"`
	MetricsName   string    `gorm:"size:256;not null;uniqueIndex:uk_metric_plugin_name,priority:2;index" json:"metrics_name"`
	MetricsChName string    `gorm:"size:256" json:"metrics_ch_name"`
	Unit          string    `gorm:"size:256" json:"unit"`
	Description   string    `gorm:"size:512" json:"description"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (MetricDescription) TableName() string { return "metrics_description" }

// MetricTagInfo 是指标可用维度（旧 metrics_tag_info 对齐）。
type MetricTagInfo struct {
	ID              uint64    `gorm:"primaryKey" json:"id"`
	PluginName      string    `gorm:"size:256;not null;uniqueIndex:uk_metric_tag_plugin_name,priority:1" json:"plugin_name"`
	MetricsName     string    `gorm:"size:256;not null;uniqueIndex:uk_metric_tag_plugin_name,priority:2;index" json:"metrics_name"`
	ConvertUnit     string    `gorm:"size:256" json:"convert_unit"`
	Tags            string    `gorm:"size:512" json:"tags"`
	DefaultTag      string    `gorm:"size:256" json:"default_tag"`
	DefaultTagValue string    `gorm:"size:256" json:"default_tag_value"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func (MetricTagInfo) TableName() string { return "metrics_tag_info" }
