package model

import (
	"time"

	"gorm.io/gorm"
)

// MetricUploadReceipt 保存同一节点最近的主机上报摘要。前缀核对每节点占一行，
// 不复制标签、指标内容和凭据。历史样本仍由各自的保留策略清理。
type MetricUploadReceipt struct {
	AgentID uint64 `gorm:"primaryKey;autoIncrement:false"`
	Recent  string `gorm:"type:text;not null"`
}

func (MetricUploadReceipt) TableName() string { return "metric_upload_receipts" }

// MetricUploadReplayPage stores bounded pages of older whole-batch
// receipts. The per-agent MetricUploadReceipt row serializes all writers.
type MetricUploadReplayPage struct {
	AgentID uint64 `gorm:"primaryKey;autoIncrement:false"`
	Bucket  uint16 `gorm:"primaryKey;autoIncrement:false"`
	Recent  string `gorm:"type:text;not null"`
}

func (MetricUploadReplayPage) TableName() string { return "metric_upload_replay_pages" }

// MetricSample 是节点指标采样点。
// 当前用数据库承载，便于单机/小规模部署；大规模场景可平滑替换为 ClickHouse。
//
// 索引说明：
//   - idx_metric_agent_name_ts(agent_id, metric, ts)：范围检索（最新值/原始样本）。
//   - idx_metric_epoch_cover(agent_id, metric, ts_unix, value)：聚合覆盖索引——
//     /metrics/series 的聚合下推在 7d 窗口要扫 ~27 万行样本，只查旧索引会对
//     800MB+ 表逐行回表（实测单请求 3s、6 图并发 25s）；value 纳入索引后零回表，
//     ts_unix 整数 epoch 让分桶算术免去逐行 strftime 文本解析（再提速 ~1.5x）。
//     两项合计把 6 图 24h 从 5.1s 压到验收线 800ms 以内。
type MetricSample struct {
	ID      uint64    `gorm:"primaryKey" json:"id"`
	AgentID uint64    `gorm:"not null;index:idx_metric_agent_name_ts,priority:1;index:idx_metric_epoch_cover,priority:1" json:"agent_id"`
	Metric  string    `gorm:"size:64;not null;index:idx_metric_agent_name_ts,priority:2;index:idx_metric_epoch_cover,priority:2" json:"metric"`
	Value   float64   `gorm:"not null;index:idx_metric_epoch_cover,priority:4" json:"value"`
	Tags    string    `gorm:"size:512" json:"tags"`
	TS      time.Time `gorm:"not null;index:idx_metric_agent_name_ts,priority:3;index" json:"ts"`
	// TSUnix 是 TS 的 Unix 秒整数副本，专供聚合分桶与范围过滤走覆盖索引
	// （SQLite 对 TEXT 时间逐行 strftime 解析是宽窗口聚合的主要 CPU 开销）。
	// 写入由 BeforeCreate 自动填充；存量行由迁移 backfillMetricTSUnix 回填。
	TSUnix int64 `gorm:"not null;default:0;index:idx_metric_epoch_cover,priority:3" json:"-"`
}

// TableName 表名。
func (MetricSample) TableName() string { return "metric_samples" }

// BeforeCreate 写入前把 TS 折算为 TSUnix（未显式赋值时）。
func (m *MetricSample) BeforeCreate(*gorm.DB) error {
	if m.TSUnix == 0 && !m.TS.IsZero() {
		m.TSUnix = m.TS.Unix()
	}
	return nil
}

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

// MetricRollup 轻量分层的指标汇总行（简易监控去 ClickHouse）：
// relation 路径在原始样本短保留（METRIC_RAW_RETENTION_HOURS，缺省 48h）后，
// 长窗口查询/聚合读本表的 5m/300s 与 1h/3600s 两个粒度；由 rollup worker
// 从原始样本增量聚合（游标推进 + 幂等 upsert，同桶跨轮合并）。
//
// 索引说明：
//   - uk_metric_rollup(agent_id, metric, step_sec, bucket)：幂等 upsert 的冲突键。
//   - idx_metric_rollup_step_bucket(step_sec, bucket)：过期清理按粒度定位过期桶。
//     唯一索引的前缀是 agent_id / metric，清理条件用不上——此前每分钟的清理
//     都是全表扫描，且 DELETE 一进入就持写锁（152 万行的库约 1 秒，撞上
//     checkpoint 时 3–5 秒，见 #157）。
type MetricRollup struct {
	ID      uint64 `gorm:"primaryKey" json:"id"`
	AgentID uint64 `gorm:"not null;uniqueIndex:uk_metric_rollup,priority:1" json:"agent_id"`
	Metric  string `gorm:"size:64;not null;uniqueIndex:uk_metric_rollup,priority:2" json:"metric"`
	StepSec int    `gorm:"not null;uniqueIndex:uk_metric_rollup,priority:3;index:idx_metric_rollup_step_bucket,priority:1" json:"step_sec"`
	// Bucket 桶起始 epoch 秒（对齐 step 秒）。
	Bucket    int64     `gorm:"not null;uniqueIndex:uk_metric_rollup,priority:4;index:idx_metric_rollup_step_bucket,priority:2" json:"bucket"`
	Avg       float64   `gorm:"not null" json:"avg"`
	Min       float64   `gorm:"not null" json:"min"`
	Max       float64   `gorm:"not null" re:"max" json:"max"`
	Sum       float64   `gorm:"not null" json:"sum"`
	Cnt       int64     `gorm:"not null" json:"cnt"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (MetricRollup) TableName() string { return "metric_rollups" }

// MetricRollupState rollup worker 的游标状态（每 step 一行）：
// LastBucket 为已完成的最后一个桶起始；下一轮从 LastBucket+step 开始。
type MetricRollupState struct {
	StepSec    int       `gorm:"primaryKey" json:"step_sec"`
	LastBucket int64     `gorm:"not null;default:0" json:"last_bucket"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (MetricRollupState) TableName() string { return "metric_rollup_states" }

// MetricLatest 每节点×指标的最新值缓存（简易监控 KPI/最新值卡专用）：
// 写入随 Ingest 顺手 upsert，读取 O(series) 点查，替代 MAX(ts) 聚合扫描。
type MetricLatest struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	AgentID   uint64    `gorm:"not null;uniqueIndex:uk_metric_latest,priority:1" json:"agent_id"`
	Metric    string    `gorm:"size:64;not null;uniqueIndex:uk_metric_latest,priority:2" json:"metric"`
	Value     float64   `gorm:"not null" json:"value"`
	TS        int64     `gorm:"not null" json:"ts"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (MetricLatest) TableName() string { return "metric_latest" }
