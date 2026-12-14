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

// MetricCatalog 是项目指标名维度表（issue #68）。
//
// /metrics/names 此前 JOIN agents 全表扫 metric_samples 取 DISTINCT metric
// （294 万行 3.7s，且每次进监控页都打一遍）。指标名变化极少，写入面
// （Ingest 上报）顺手登记 (project_id, metric)，查询面只读本表——
// 唯一索引 (project_id, metric) 前缀点查 + 天然有序（免临时 B-Tree 排序），
// 行数 = 项目指标基数（几十行），不再触碰采样表。
//
// 存量数据由迁移期 RepairData 一次性回填（空表门控，见 backfillMetricCatalog）。
type MetricCatalog struct {
	ID        uint64 `gorm:"primaryKey" json:"id"`
	ProjectID uint64 `gorm:"not null;uniqueIndex:uk_metric_catalog_project_metric,priority:1" json:"project_id"`
	Metric    string `gorm:"size:64;not null;uniqueIndex:uk_metric_catalog_project_metric,priority:2" json:"metric"`
}

func (MetricCatalog) TableName() string { return "metric_catalog" }
