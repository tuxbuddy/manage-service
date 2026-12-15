// Package bpfevent 实现 bpf-event/v1 遥测契约的控制面摄取侧校验
// （issue #8，对齐 tuxbuddy/system-monitor PR #44 与 manage-agent#1/#8）。
//
// 本包是 manage-agent internal/bpfevent（契约的节点侧实现）的摄取侧移植：
// 字段规则、kind 命名表与错误码逐字保持一致——同一份事件在两侧必须给出
// 一致的判定与相同的错误码，否则跨仓消费时会分叉。真相源：
//   - 机器可读 Schema：tuxbuddy/system-monitor docs/superpowers/specs/2026-12-12-bpf-event-schema.json
//   - 黄金向量：本包 testdata/bpf-event-vectors.json（自 manage-agent 同步）
//
// 设计约定（与节点侧一致）：
//   - 直方图批次以「单值代表 + 产物引用」承载：value = 代表分位（p99，
//     桶上界近似）；完整桶分布在摄取侧展开入库（bpf_histogram_buckets）。
//   - 未知字段忽略（向前兼容）；source / resource_id 为可选身份字段。
package bpfevent

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SchemaID 是线格式版本标识（与 system-monitor / manage-agent 侧必须一致）。
const SchemaID = "bpf-event/v1"

// EventKind 描述一类事件的 kind 与固定单位。
type EventKind struct {
	Kind        string `json:"kind"`
	Unit        string `json:"unit"`
	Description string `json:"description"`
}

// EventKinds 是共享的 kind 命名表（与 manage-agent internal/bpfevent 同序同文）。
var EventKinds = []EventKind{
	{Kind: "sched.runqlat", Unit: "nanoseconds", Description: "运行队列等待延迟"},
	{Kind: "blockio.latency", Unit: "microseconds", Description: "块 I/O 延迟"},
	{Kind: "blockio.error", Unit: "count", Description: "块 I/O 错误"},
	{Kind: "net.tcp_retrans", Unit: "count", Description: "TCP 重传次数"},
	{Kind: "memory.oom", Unit: "count", Description: "OOM 事件次数"},
	{Kind: "vfs.read", Unit: "microseconds", Description: "VFS 读延迟"},
	{Kind: "vfs.write", Unit: "microseconds", Description: "VFS 写延迟"},
	{Kind: "vfs.open", Unit: "microseconds", Description: "文件打开延迟"},
	{Kind: "vfs.fsync", Unit: "microseconds", Description: "fsync/fdatasync 延迟"},
	{Kind: "memory.major_fault", Unit: "count", Description: "Major Page Fault 次数"},
	{Kind: "memory.direct_reclaim", Unit: "microseconds", Description: "直接内存回收(Direct Reclaim)耗时"},
	{Kind: "net.skb_drop", Unit: "count", Description: "内核协议栈丢包(kfree_skb)次数"},
	{Kind: "irq.hardirq", Unit: "microseconds", Description: "硬中断耗时"},
	{Kind: "irq.softirq", Unit: "microseconds", Description: "软中断耗时"},
	{Kind: "sched.wakeup_latency", Unit: "nanoseconds", Description: "进程唤醒延迟"},
	{Kind: "sched.migrations", Unit: "count", Description: "CPU 迁移次数"},
	{Kind: "disk.smart", Unit: "count", Description: "磁盘 SMART 劣化计数"},
	{Kind: "memory.edac", Unit: "count", Description: "EDAC 内存纠错计数"},
	{Kind: "cpu.throttling", Unit: "percent", Description: "CPU 节流占比（nr_throttled/nr_periods）"},
	{Kind: "blockio.q2g", Unit: "microseconds", Description: "块 I/O 延迟 Q2G（进队列→获得请求）"},
	{Kind: "blockio.q2d", Unit: "microseconds", Description: "块 I/O 延迟 Q2D（进队列→下发驱动）"},
	{Kind: "blockio.d2c", Unit: "microseconds", Description: "块 I/O 延迟 D2C（下发→完成）"},
	{Kind: "blockio.io_size", Unit: "bytes", Description: "块 I/O 大小分布"},
	{Kind: "kernel.hung_task", Unit: "count", Description: "内核 hungtask（任务阻塞超时）事件次数"},
	{Kind: "kernel.softlockup", Unit: "count", Description: "内核 softlockup（软死锁）事件次数"},
	{Kind: "profile.oncpu", Unit: "count", Description: "On-CPU 采样样本数（火焰图制品）"},
}

// KindOf 查 kind 对应的定义。
func KindOf(kind string) (EventKind, bool) {
	for _, k := range EventKinds {
		if k.Kind == kind {
			return k, true
		}
	}
	return EventKind{}, false
}

// Error 携带稳定错误码（与 system-monitor / manage-agent 侧逐字一致；勿改名）。
type Error struct {
	Code string
	Msg  string
}

// Error 实现 error 接口。
func (e *Error) Error() string {
	return e.Code + ": " + e.Msg
}

func newError(code, msg string) *Error {
	return &Error{Code: code, Msg: msg}
}

// ErrorCode 提取稳定错误码；非契约错误返回空串。
func ErrorCode(err error) string {
	var e *Error
	if ok := asContractError(err, &e); ok {
		return e.Code
	}
	return ""
}

func asContractError(err error, target **Error) bool {
	for err != nil {
		if e, ok := err.(*Error); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// ValidateEvent 校验一条 bpf-event/v1 事件；错误码与 Rust / manage-agent 侧一一对应。
func ValidateEvent(raw []byte) error {
	obj, err := decodeObject(raw, "not_object", "事件必须是 JSON 对象")
	if err != nil {
		return err
	}
	return ValidateEventMap(obj)
}

// ValidateEventMap 校验已解析的事件对象（校验器与摘要计算共用同一条规则）。
func ValidateEventMap(obj map[string]any) error {
	schema, ok := obj["schema"].(string)
	if !ok {
		return newError("missing_schema", "事件缺少 schema 字段")
	}
	if schema != SchemaID {
		return newError("schema_mismatch", "schema 版本必须是 "+SchemaID)
	}
	kind, ok := obj["kind"].(string)
	if !ok {
		return newError("missing_kind", "事件缺少 kind 字段")
	}
	ek, ok := KindOf(kind)
	if !ok {
		return newError("unknown_kind", "kind 不在共享命名表内")
	}
	observedAt, ok := obj["observed_at"].(string)
	if !ok {
		return newError("missing_observed_at", "事件缺少 observed_at 字段")
	}
	if !validRFC3339UTC(observedAt) {
		return newError("bad_observed_at", "observed_at 需为 RFC3339 UTC")
	}
	value, ok := obj["value"]
	if !ok {
		return newError("missing_value", "事件缺少 value 字段")
	}
	if !isNumber(value) {
		return newError("value_not_number", "value 必须是数值")
	}
	unit, ok := obj["unit"].(string)
	if !ok {
		return newError("missing_unit", "事件缺少 unit 字段")
	}
	if unit != ek.Unit {
		return newError("unit_mismatch", "unit 与 kind 的单位不一致")
	}
	if raw, ok := obj["labels"]; ok {
		labels, isMap := raw.(map[string]any)
		if !isMap {
			return newError("bad_labels", "labels 必须是对象")
		}
		for k, val := range labels {
			if strings.TrimSpace(k) == "" {
				return newError("bad_labels", "labels 的键不能为空")
			}
			switch val.(type) {
			case string, bool:
			default:
				if !isNumber(val) {
					return newError("bad_labels", "labels 的值只能是字符串/数值/布尔")
				}
			}
		}
	}
	if raw, ok := obj["artifact_ref"]; ok && raw != nil {
		if _, isStr := raw.(string); !isStr {
			return newError("bad_artifact_ref", "artifact_ref 只能是字符串或 null")
		}
	}
	return nil
}

// ValidateHistogram 校验直方图（桶定义共享）；错误码与 Rust / manage-agent 侧一一对应。
func ValidateHistogram(raw []byte) error {
	obj, err := decodeObject(raw, "histogram_not_object", "直方图必须是 JSON 对象")
	if err != nil {
		return err
	}
	return ValidateHistogramMap(obj)
}

// ValidateHistogramMap 校验已解析的直方图对象。除共享的桶规则外，允许携带
// 可选的 count/sum/min/max 汇总字段（节点侧内核聚合产物）；携带时必须是数值。
func ValidateHistogramMap(obj map[string]any) error {
	rawBuckets, ok := obj["buckets"]
	if !ok {
		return newError("histogram_missing_buckets", "直方图缺少 buckets 数组")
	}
	buckets, ok := rawBuckets.([]any)
	if !ok {
		return newError("histogram_missing_buckets", "直方图缺少 buckets 数组")
	}
	if len(buckets) == 0 {
		return newError("histogram_empty_buckets", "直方图 buckets 不能为空")
	}
	var lastLE float64
	var lastCount uint64
	for i, b := range buckets {
		bucket, isMap := b.(map[string]any)
		if !isMap {
			return newError("histogram_bad_bucket", "桶必须是对象")
		}
		leNum, ok := bucket["le"].(json.Number)
		if !ok {
			return newError("histogram_bad_bucket", "桶缺少数值 le")
		}
		le, err := leNum.Float64()
		if err != nil {
			return newError("histogram_bad_bucket", "桶缺少数值 le")
		}
		countNum, ok := bucket["count"].(json.Number)
		if !ok {
			return newError("histogram_bad_bucket", "桶缺少非负整数 count")
		}
		// 节点侧走 u64（Rust as_u64），这里必须同样按 uint64 解析：
		// 按 int64 解析会把超过 i64::MAX 的累计计数误判成非法桶。
		count, err := strconv.ParseUint(countNum.String(), 10, 64)
		if err != nil {
			return newError("histogram_bad_bucket", "桶缺少非负整数 count")
		}
		if i > 0 {
			if le <= lastLE {
				return newError("histogram_le_not_ascending", "桶上界 le 必须严格升序")
			}
			if count < lastCount {
				return newError("histogram_count_decreasing", "累计计数不能回退")
			}
		}
		lastLE = le
		lastCount = count
	}
	for _, field := range []string{"count", "sum", "min", "max"} {
		if raw, ok := obj[field]; ok && raw != nil && !isNumber(raw) {
			return newError("histogram_bad_summary", field+" 汇总字段必须是数值")
		}
	}
	return nil
}

// HistogramSummary 是直方图的分位数摘要（桶上界近似，保守不夸大）。
type HistogramSummary struct {
	Buckets    int
	TotalCount uint64
	P50        float64
	P99        float64
}

// HistogramSummaryOf 计算已解析直方图的分位数摘要。
func HistogramSummaryOf(obj map[string]any) (HistogramSummary, error) {
	if err := ValidateHistogramMap(obj); err != nil {
		return HistogramSummary{}, err
	}
	buckets, _ := obj["buckets"].([]any)
	total := uint64(0)
	if len(buckets) > 0 {
		if last, ok := buckets[len(buckets)-1].(map[string]any); ok {
			if n, ok := last["count"].(json.Number); ok {
				if v, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
					total = v
				}
			}
		}
	}
	quantile := func(q float64) float64 {
		if total == 0 {
			return 0
		}
		target := uint64(math.Ceil(float64(total) * q))
		for _, b := range buckets {
			bucket, ok := b.(map[string]any)
			if !ok {
				continue
			}
			le := 0.0
			if n, ok := bucket["le"].(json.Number); ok {
				le, _ = n.Float64()
			}
			count := uint64(0)
			if n, ok := bucket["count"].(json.Number); ok {
				if v, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
					count = v
				}
			}
			if count >= target {
				return le
			}
		}
		if last, ok := buckets[len(buckets)-1].(map[string]any); ok {
			if n, ok := last["le"].(json.Number); ok {
				le, _ := n.Float64()
				return le
			}
		}
		return 0
	}
	return HistogramSummary{
		Buckets:    len(buckets),
		TotalCount: total,
		P50:        quantile(0.5),
		P99:        quantile(0.99),
	}, nil
}

// HistogramBucketsOf 返回排序后的桶上界/计数对（供入库展开）。
func HistogramBucketsOf(obj map[string]any) ([]Bucket, error) {
	if err := ValidateHistogramMap(obj); err != nil {
		return nil, err
	}
	raw, _ := obj["buckets"].([]any)
	out := make([]Bucket, 0, len(raw))
	for _, b := range raw {
		bucket, _ := b.(map[string]any)
		item := Bucket{}
		if n, ok := bucket["le"].(json.Number); ok {
			item.LE, _ = n.Float64()
		}
		if n, ok := bucket["count"].(json.Number); ok {
			if v, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
				item.Count = v
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// Bucket 是直方图的单个累计桶（le 为桶上界，count 为累计计数）。
type Bucket struct {
	LE    float64
	Count uint64
}

// HistogramSummaries 是可选汇总字段的取值（count/sum/min/max）。
// 节点侧未携带时按桶近似回填：count=末桶累计，sum/min/max 用桶下界近似。
type HistogramSummaries struct {
	Count uint64
	Sum   float64
	Min   float64
	Max   float64
}

// HistogramSummariesOf 提取汇总字段；缺失时从桶近似推导（保守取下界）。
func HistogramSummariesOf(obj map[string]any) HistogramSummaries {
	out := HistogramSummaries{}
	if n, ok := obj["count"].(json.Number); ok {
		if v, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
			out.Count = v
		}
	}
	if n, ok := obj["sum"].(json.Number); ok {
		out.Sum, _ = n.Float64()
	}
	if n, ok := obj["min"].(json.Number); ok {
		out.Min, _ = n.Float64()
	}
	if n, ok := obj["max"].(json.Number); ok {
		out.Max, _ = n.Float64()
	}
	buckets, _ := obj["buckets"].([]any)
	if out.Count == 0 && len(buckets) > 0 {
		if last, ok := buckets[len(buckets)-1].(map[string]any); ok {
			if n, ok := last["count"].(json.Number); ok {
				if v, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
					out.Count = v
				}
			}
		}
	}
	// min/max/sum 未携带时用桶边界近似：min=首桶上界（最保守的可见值），
	// max=末桶上界，sum 用各桶增量×下界近似（下界近似不夸大）。
	if len(buckets) > 0 {
		if out.Min == 0 {
			if first, ok := buckets[0].(map[string]any); ok {
				if n, ok := first["le"].(json.Number); ok {
					out.Min, _ = n.Float64()
				}
			}
		}
		if out.Max == 0 {
			if last, ok := buckets[len(buckets)-1].(map[string]any); ok {
				if n, ok := last["le"].(json.Number); ok {
					out.Max, _ = n.Float64()
				}
			}
		}
		if out.Sum == 0 {
			var prevLE, prevCount float64
			for i, b := range buckets {
				bucket, _ := b.(map[string]any)
				le := 0.0
				if n, ok := bucket["le"].(json.Number); ok {
					le, _ = n.Float64()
				}
				count := 0.0
				if n, ok := bucket["count"].(json.Number); ok {
					count, _ = n.Float64()
				}
				delta := count
				if i > 0 {
					delta = count - prevCount
				}
				lower := prevLE
				if i == 0 {
					lower = le
				}
				out.Sum += delta * lower
				prevLE, prevCount = le, count
			}
		}
	}
	return out
}

// decodeObject 解析 JSON 对象（数字用 json.Number 保留精度）。
func decodeObject(raw []byte, code, msg string) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, newError(code, msg+"（JSON 解析失败）")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, newError(code, msg)
	}
	return obj, nil
}

// isNumber 判定是否为数值（json.Number 与 Go 原生数值都算）。
func isNumber(v any) bool {
	switch v.(type) {
	case json.Number, float64, float32, int, int32, int64, uint, uint32, uint64:
		return true
	default:
		return false
	}
}

// validRFC3339UTC 只接受 YYYY-MM-DDTHH:MM:SSZ（与 Rust 侧同口径）。
func validRFC3339UTC(s string) bool {
	if len(s) != 20 {
		return false
	}
	if s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' || s[19] != 'Z' {
		return false
	}
	num := func(part string) (int, bool) {
		for _, c := range part {
			if c < '0' || c > '9' {
				return 0, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	year, ok1 := num(s[0:4])
	month, ok2 := num(s[5:7])
	day, ok3 := num(s[8:10])
	hour, ok4 := num(s[11:13])
	minute, ok5 := num(s[14:16])
	second, ok6 := num(s[17:19])
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) {
		return false
	}
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return false
	}
	if hour > 23 || minute > 59 || second > 60 {
		return false
	}
	// Rust 侧 parse_rfc3339_utc 拒绝早于 1970 的时刻（证据契约里没有
	// 纪元秒表示），摄取侧必须同口径拒绝。
	if daysFromCivil(year, month, day)*86400+
		int64(hour)*3600+int64(minute)*60+int64(second) < 0 {
		return false
	}
	return true
}

// daysFromCivil 计算公历日期距 1970-01-01 的天数（Howard Hinnant 算法，
// 与 Rust 侧 evidence.rs 的 days_from_civil 同实现）。
func daysFromCivil(y, m, d int) int64 {
	if m <= 2 {
		y--
	}
	var era int64
	if y >= 0 {
		era = int64(y / 400)
	} else {
		era = int64((y - 399) / 400)
	}
	yoe := int64(y) - era*400
	var mp int64
	if m > 2 {
		mp = int64(m - 3)
	} else {
		mp = int64(m + 9)
	}
	doy := (153*mp+2)/5 + int64(d) - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// ParseObservedAt 把契约格式的 observed_at 解析为 UTC time（供入库）。
func ParseObservedAt(raw string) (time.Time, bool) {
	if !validRFC3339UTC(raw) {
		return time.Time{}, false
	}
	parsed, err := time.ParseInLocation("2006-01-02T15:04:05Z", raw, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

// ValidObservedAt 判断 observed_at 是否符合契约格式（供分流解码预检）。
func ValidObservedAt(raw string) bool {
	return validRFC3339UTC(raw)
}

// CanonicalLabels 把 labels 归一化成 JSON 字符串（键排序，供 tags 列与
// event_id 去重指纹使用）。
func CanonicalLabels(labels map[string]any) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		encoded, _ := json.Marshal(key)
		buf.Write(encoded)
		buf.WriteByte(':')
		encoded, _ = json.Marshal(labels[key])
		buf.Write(encoded)
	}
	buf.WriteByte('}')
	return buf.String()
}
