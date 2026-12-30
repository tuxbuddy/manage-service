package model

import "time"

// BPFHistogramSample 保存一次 bpf-event/v1 直方图批次的摘要行（issue #8）。
//
// 分层存储约定：关系库保存「近期摘要 + 桶分布」作为降级查询面（ClickHouse
// 未启用或离线时主链路不受影响）；ClickHouse 启用时逐桶镜像一份用于
// 长期分析（见 internal/app/bpftelemetry/clickhouse.go）。
// observed_at 是事件在内核/节点发生的原始时间（spool 补发时保持不变），
// ingested_at 是服务端入库时间，两者绝不互相覆盖。
type BPFHistogramSample struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	EventID      string    `gorm:"size:64;not null;uniqueIndex:uq_bpf_hist_event" json:"event_id"`
	AgentID      uint64    `gorm:"not null;index:idx_bpf_hist_query,priority:1" json:"agent_id"`
	ResourceID   string    `gorm:"size:128;index:idx_bpf_hist_query,priority:2" json:"resource_id,omitempty"`
	Kind         string    `gorm:"size:64;not null;index:idx_bpf_hist_query,priority:3" json:"kind"`
	Unit         string    `gorm:"size:32;not null" json:"unit"`
	BucketCount  int       `gorm:"not null;default:0" json:"bucket_count"`
	TotalCount   uint64    `gorm:"not null;default:0" json:"total_count"`
	Sum          float64   `json:"sum"`
	Min          float64   `json:"min"`
	Max          float64   `json:"max"`
	P50          float64   `json:"p50"`
	P99          float64   `json:"p99"`
	LabelsJSON   string    `gorm:"type:text" json:"labels"`
	ArtifactRef  string    `gorm:"size:255" json:"artifact_ref,omitempty"`
	Source       string    `gorm:"size:128" json:"source,omitempty"`
	Quality      string    `gorm:"size:16;not null;default:valid;index" json:"quality"`
	Reason       string    `gorm:"size:255" json:"reason,omitempty"`
	Plugin       string    `gorm:"size:128" json:"plugin,omitempty"`
	AgentVersion string    `gorm:"size:64" json:"version,omitempty"`
	ObservedAt   time.Time `gorm:"not null;index:idx_bpf_hist_query,priority:4;index" json:"observed_at"`
	IngestedAt   time.Time `gorm:"not null" json:"ingested_at"`
}

func (BPFHistogramSample) TableName() string { return "bpf_histogram_samples" }

// BPFHistogramRollup 是直方图的存储层 rollup 行（issue #44）。
//
// Count 保留旧版按 le 累加的计数。BucketDelta 存放同一批次相邻累计桶之差，
// 再按 le 累加。不同批次即使跳过不同的中间桶，仍能还原累计分布。
//
// LE = RollupTotalLE（-1）的行是「总量行」：count 存该时间桶内的总样本数
// （Σ 批次 Summaries.Count），作为分位分母。分布行不能承担分母——同一批次
// 的 total 在每个 le 行上都重复，直接求和会按 le 数量放大。
//
// 唯一键 (granularity, bucket_start, agent_id, resource_id, kind, le) 保证
// 同桶重复上报按 count 累加（幂等由上游 event_id 去重保证：只有新插入的批次
// 才写 rollup）。
type BPFHistogramRollup struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	Granularity string    `gorm:"size:8;not null;uniqueIndex:uq_bpf_rollup,priority:1;index:idx_bpf_rollup_query,priority:1" json:"granularity"`
	BucketStart time.Time `gorm:"not null;uniqueIndex:uq_bpf_rollup,priority:2" json:"bucket_start"`
	AgentID     uint64    `gorm:"not null;uniqueIndex:uq_bpf_rollup,priority:3;index:idx_bpf_rollup_query,priority:2" json:"agent_id"`
	ResourceID  string    `gorm:"size:128;not null;uniqueIndex:uq_bpf_rollup,priority:4" json:"resource_id,omitempty"`
	Kind        string    `gorm:"size:64;not null;uniqueIndex:uq_bpf_rollup,priority:5" json:"kind"`
	LE          float64   `gorm:"not null;uniqueIndex:uq_bpf_rollup,priority:6" json:"le"`
	Count       uint64    `gorm:"not null" json:"count"`
	// TerminatedTotal 是「在 le 处终止」的批次的总量之和（#46）：节点侧只发
	// 累计计数 > 0 的桶，故一个批次在更大 le 上的累计计数等于它的总量。
	// 合并时把本列按 le 向前结转，才能还原单调的累计曲线（见 merge.go）。
	TerminatedTotal uint64 `gorm:"not null;default:0" json:"terminated_total"`
	// On the total row this is the number of observations covered by the
	// new per-bucket deltas. Existing rows and older writers start at zero.
	BucketDelta uint64    `gorm:"not null;default:0" json:"bucket_delta"`
	ObservedAt  time.Time `gorm:"not null;index:idx_bpf_rollup_query,priority:3" json:"observed_at"`
	IngestedAt  time.Time `gorm:"not null" json:"ingested_at"`
}

func (BPFHistogramRollup) TableName() string { return "bpf_histogram_rollups" }

// RollupTotalLE 是 rollup 总量行的哨兵 le（-1）。节点侧 le 恒为正（
// BucketLE = 1 << slot），-1 不会与真实桶上界冲突。
const RollupTotalLE = -1.0

// BPFHistogramBucket 是直方图的逐桶展开行（le=桶上界，count=累计计数）。
// 查询桶分布 / 分位数时按 sample 归并；ClickHouse 镜像表同构。
type BPFHistogramBucket struct {
	ID         uint64    `gorm:"primaryKey" json:"id"`
	SampleID   uint64    `gorm:"not null;index:idx_bpf_hist_bucket_sample,priority:1" json:"sample_id"`
	AgentID    uint64    `gorm:"not null;index:idx_bpf_hist_bucket_query,priority:1" json:"agent_id"`
	ResourceID string    `gorm:"size:128;index:idx_bpf_hist_bucket_query,priority:2" json:"resource_id,omitempty"`
	Kind       string    `gorm:"size:64;not null;index:idx_bpf_hist_bucket_query,priority:3" json:"kind"`
	LE         float64   `gorm:"not null" json:"le"`
	Count      uint64    `gorm:"not null" json:"count"`
	ObservedAt time.Time `gorm:"not null;index:idx_bpf_hist_bucket_query,priority:4" json:"observed_at"`
	IngestedAt time.Time `gorm:"not null" json:"ingested_at"`
}

func (BPFHistogramBucket) TableName() string { return "bpf_histogram_buckets" }

// BPFKernelEvent 保存 bpf-event/v1 内核事件（OOM Kill、进程异常退出、
// TCP Reset、慢 IO 等）。event_id 由服务端按事件内容指纹计算（agent 重试
// / spool 补发产生相同指纹），唯一索引幂等去重，避免重复告警。
type BPFKernelEvent struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	EventID      string    `gorm:"size:64;not null;uniqueIndex:uq_bpf_event_id" json:"event_id"`
	AgentID      uint64    `gorm:"not null;index:idx_bpf_event_query,priority:1" json:"agent_id"`
	ResourceID   string    `gorm:"size:128;index:idx_bpf_event_query,priority:2" json:"resource_id,omitempty"`
	Kind         string    `gorm:"size:64;not null;index:idx_bpf_event_query,priority:3" json:"kind"`
	Severity     string    `gorm:"size:16;not null;default:info;index:idx_bpf_event_query,priority:4" json:"severity"`
	Value        float64   `json:"value"`
	Unit         string    `gorm:"size:32;not null" json:"unit"`
	LabelsJSON   string    `gorm:"type:text" json:"labels"`
	PayloadJSON  string    `gorm:"type:text" json:"payload_json"`
	ArtifactRef  string    `gorm:"size:255" json:"artifact_ref,omitempty"`
	Source       string    `gorm:"size:128" json:"source,omitempty"`
	Quality      string    `gorm:"size:16;not null;default:valid;index" json:"quality"`
	Reason       string    `gorm:"size:255" json:"reason,omitempty"`
	Plugin       string    `gorm:"size:128" json:"plugin,omitempty"`
	AgentVersion string    `gorm:"size:64" json:"version,omitempty"`
	ObservedAt   time.Time `gorm:"not null;index:idx_bpf_event_query,priority:5;index" json:"observed_at"`
	IngestedAt   time.Time `gorm:"not null" json:"ingested_at"`
}

func (BPFKernelEvent) TableName() string { return "bpf_kernel_events" }

// BPF 遥测质量标记（Evidence Contract 分级：valid / stale / unsupported / error）。
const (
	BPFQualityValid = "valid"
	BPFQualityStale = "stale"
	// Unsupported / Error 属 Evidence Contract 的**采集面**产出（system-monitor /
	// 插件证据面）。bpf-event/v1 契约没有 quality 字段，bpftelemetry 摄取只按
	// 时间派生 valid / stale ⇒ 本仓目前没有这两个值的写入方；保留常量是为了
	// 四态枚举完整，别据此以为控制面会收到 unsupported / error。
	BPFQualityUnsupported = "unsupported"
	BPFQualityError       = "error"
)

// 内核事件缺省严重级；payload 未显式携带 severity 时按 kind 推导。
func DefaultBPFSeverity(kind string) string {
	switch kind {
	case "memory.oom":
		return "critical"
	case "net.skb_drop", "net.tcp_retrans", "memory.direct_reclaim":
		return "warning"
	case "cpu.throttling":
		// 节流即争用降级（业务慢但 CPU 不高）：与直接回收同级，供告警
		// 规则按 severity 过滤与联动诊断链。
		return "warning"
	default:
		return "info"
	}
}
