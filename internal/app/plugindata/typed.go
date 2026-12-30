// typed.go 按 PluginData.data_type（field 10）分流解码（issue #8）。
//
// 旧链路把所有 data 一律当 MetricsData 解析：收到 OTLP Metrics(21) / OTLP
// Logs(23) / TMByte(5) 等新类型时会被错误解码或静默丢弃。这里收敛为显式
// 白名单——白名单内按类型解码并按 bpf-event/v1 契约校验（错误码与
// manage-agent / system-monitor 侧一致），白名单外返回可诊断错误，不做
// 猜测性解析。
//
// 摄取载荷形态（与节点侧批量分片对齐；data 支持单对象或对象数组）：
//   - data_type=41 直方图批次：{schema, kind, observed_at, unit, buckets:
//     [{le,count}], count/sum/min/max(可选汇总), labels/source/resource_id/
//     artifact_ref(可选)}；桶规则走共享 ValidateHistogramMap，批次信封
//     （schema/kind/observed_at/unit）与事件同规则。
//   - data_type=42 内核事件：标准 bpf-event/v1 事件（ValidateEventMap）。
package plugindata

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/tuxbuddy/manage-service/internal/app/bpfevent"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"google.golang.org/protobuf/encoding/protowire"
)

// data_type 白名单（枚举值对齐旧 plugin.proto 的 DataType 分配段）。
const (
	// DataTypeUnspecified / DataTypeTMMetrics：旧 MetricsData 路径（现状）。
	DataTypeUnspecified = 0
	DataTypeTMMetrics   = 1
	// DataTypeBPFHistogram：bpf-event/v1 直方图批次（受控 JSON 载荷）。
	DataTypeBPFHistogram = 41
	// DataTypeBPFKernelEvent：bpf-event/v1 内核事件（OOM Kill / 进程异常
	// 退出 / TCP Reset / 慢 IO 等，低频高诊断价值）。
	DataTypeBPFKernelEvent = 42
	// DataTypeRelayOpenEvent：中继 OPEN 审计事件批次（manage-service#82）。
	DataTypeRelayOpenEvent = 43
	// DataTypeVulnFinding：漏洞扫描插件发现批次（TuxBuddy#32 分期 4，
	// manage-agent#123 vuln-scanner）。载荷=一次扫描的全量发现（控制面按
	// 批次对账：不在最新批次里的旧发现自动 resolved）。
	DataTypeVulnFinding = 44
	// DataTypeBaselineFinding：安全基线扫描插件发现批次（TuxBuddy#35 一期，
	// manage-agent#126 baseline-scanner）。载荷=一次扫描的全量不合规项
	// （fail/warning/suggestion；控制面按批次对账，缺席即 resolved，空
	// data 条目跳过——扫描无发现 ≠ 清空已有发现）。插件名必须
	// baseline-scanner。
	DataTypeBaselineFinding = 45
)

// UnsupportedDataTypeError 是未知 data_type 的可诊断错误（HTTP 层透出 4xx）。
type UnsupportedDataTypeError struct {
	DataType int
}

func (e *UnsupportedDataTypeError) Error() string {
	return fmt.Sprintf("unsupported plugin data_type %d (allowed: 0/1 legacy metrics, "+
		"41 bpf histogram, 42 bpf kernel event, 43 relay open event, 44 vuln finding, "+
		"45 baseline finding)", e.DataType)
}

// TypedItem 是一条归一化后的类型化遥测条目（校验已通过）。
type TypedItem struct {
	Raw         []byte // 原始 JSON 文本（payload_json 透传）
	Kind        string
	Unit        string
	ObservedAt  string // 契约格式的原始时间（RFC3339 UTC，绝不改写）
	Source      string
	ResourceID  string
	ArtifactRef string
	Labels      map[string]any
	// 直方图批次（data_type=41）专属；IsHistogram 区分。
	IsHistogram bool
	Buckets     []bpfevent.Bucket
	Summaries   bpfevent.HistogramSummaries
	P50, P99    float64
	// 内核事件（data_type=42）专属。
	Value float64
}

// RelayOpenEvent 是一条中继 OPEN 审计事件（data_type=43 载荷条目）。
type RelayOpenEvent struct {
	TraceID    string `json:"trace_id"`
	NodeID     string `json:"node_id"`
	Origin     string `json:"origin"`
	Target     string `json:"target"`
	Service    string `json:"service"`
	Result     string `json:"result"`
	DurationMs int64  `json:"duration_ms"`
	Bytes      int64  `json:"bytes"`
	ObservedAt string `json:"observed_at"`
}

// VulnPluginFinding 是 vuln-scanner 插件上报的一条漏洞发现（data_type=44）。
type VulnPluginFinding struct {
	// VulnerabilityID 是扫描器漏洞主键（trivy = CVE 或 GHSA 等）。
	VulnerabilityID  string `json:"vulnerability_id"`
	CVEID            string `json:"cve_id,omitempty"`
	PackageName      string `json:"package_name"`
	InstalledVersion string `json:"installed_version"`
	FixedVersion     string `json:"fixed_version,omitempty"`
	// Severity 是扫描器输出的定性词（CRITICAL/HIGH/MEDIUM/LOW/UNKNOWN）。
	Severity string `json:"severity"`
	// Ecosystem 是发现来源标签（fs 扫描 = 扫描根路径，控制面展示用）。
	Ecosystem string `json:"ecosystem,omitempty"`
	Title     string `json:"title,omitempty"`
}

// BaselinePluginFinding 是 baseline-scanner 插件上报的一条不合规基线项
// （data_type=45）。
type BaselinePluginFinding struct {
	// BaselineID 是规则稳定标识（oscap = 规则 id；lynis = 测试编号）。
	BaselineID string `json:"baseline_id"`
	// Title 是人类可读描述。
	Title string `json:"title"`
	// Severity HIGH/MEDIUM/LOW/UNKNOWN（未知值归 UNKNOWN 不拒收）。
	Severity string `json:"severity,omitempty"`
	// Engine 是引擎标识，白名单 oscap|lynis。
	Engine string `json:"engine"`
	// Remediation 修复建议（可选）；Category 类别（可选）。
	Remediation string `json:"remediation,omitempty"`
	Category    string `json:"category,omitempty"`
}

// TypedPayload 是一次上报的完整分流结果。
type TypedPayload struct {
	Plugin     string
	Version    string
	Attr       map[string]string
	DataType   int
	Compressed bool
	EdgePlan   *model.EdgePlanRun
	Items      []TypedItem
	// 中继 OPEN 审计批次（data_type=43）。
	RelayOpenEvents []RelayOpenEvent
	// 漏洞发现批次（data_type=44）。
	VulnFindings []VulnPluginFinding
	// 基线发现批次（data_type=45）。
	BaselineFindings []BaselinePluginFinding
}

// DecodeTyped 解码并按 data_type 白名单分流。data_type 0/1（旧 MetricsData）
// 返回 (nil, nil)，调用方回退旧路径；未知类型返回 *UnsupportedDataTypeError。
func DecodeTyped(raw []byte) (*TypedPayload, error) {
	body, compressed, err := decompress(raw)
	if err != nil {
		return nil, err
	}
	shell, err := parseShell(body)
	if err != nil {
		return nil, err
	}
	if shell.plugin == "" {
		return nil, errors.New("plugin name is empty")
	}
	out := &TypedPayload{
		Plugin: shell.plugin, Version: shell.version, Attr: shell.attr,
		DataType: shell.dataType, Compressed: compressed,
	}
	if strings.HasPrefix(shell.plugin, edgePlanPrefix) {
		plan, err := decodeEdgePlan(shell)
		if err != nil {
			return nil, err
		}
		out.EdgePlan = plan
		return out, nil
	}
	switch shell.dataType {
	case DataTypeUnspecified, DataTypeTMMetrics:
		return nil, nil
	case DataTypeBPFHistogram, DataTypeBPFKernelEvent:
	case DataTypeVulnFinding:
		for _, data := range shell.dataEntries {
			findings, err := decodeVulnFindings(data)
			if err != nil {
				return nil, err
			}
			out.VulnFindings = append(out.VulnFindings, findings...)
			if len(out.VulnFindings) > 2000 {
				return nil, errors.New("vuln finding batch too large (max 2000)")
			}
		}
		return out, nil
	case DataTypeRelayOpenEvent:
		for _, data := range shell.dataEntries {
			events, err := decodeRelayOpenEventItems(data)
			if err != nil {
				return nil, err
			}
			out.RelayOpenEvents = append(out.RelayOpenEvents, events...)
			if len(out.RelayOpenEvents) > 1000 {
				return nil, errors.New("relay open event batch too large (max 1000)")
			}
		}
		return out, nil
	case DataTypeBaselineFinding:
		for _, data := range shell.dataEntries {
			findings, err := decodeBaselineFindings(data)
			if err != nil {
				return nil, err
			}
			out.BaselineFindings = append(out.BaselineFindings, findings...)
			if len(out.BaselineFindings) > 1000 {
				return nil, errors.New("baseline finding batch too large (max 1000)")
			}
		}
		return out, nil
	default:
		return nil, &UnsupportedDataTypeError{DataType: shell.dataType}
	}
	for _, data := range shell.dataEntries {
		items, err := decodeTypedItems(data, shell.dataType)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, items...)
	}
	return out, nil
}

// decodeVulnFindings 解析一份 data 字节（JSON 对象数组，字段见
// VulnPluginFinding）；漏洞 ID/包名/已装版本是必填，其余可选。
func decodeVulnFindings(data []byte) ([]VulnPluginFinding, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var findings []VulnPluginFinding
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&findings); err != nil {
		return nil, errors.New("vuln findings payload is not valid JSON: " + err.Error())
	}
	for i := range findings {
		row := &findings[i]
		row.VulnerabilityID = strings.TrimSpace(row.VulnerabilityID)
		row.PackageName = strings.TrimSpace(row.PackageName)
		row.InstalledVersion = strings.TrimSpace(row.InstalledVersion)
		if row.VulnerabilityID == "" || row.PackageName == "" || row.InstalledVersion == "" {
			return nil, errors.New("vuln finding requires vulnerability_id, package_name and installed_version")
		}
		row.Severity = severityWord(row.Severity)
	}
	return findings, nil
}

// decodeBaselineFindings 解析一份 data 字节（JSON 对象数组，字段见
// BaselinePluginFinding）；baseline_id/title/engine 必填，engine 白名单
// oscap|lynis。空 data 条目跳过（返回 nil）——基线扫描「无发现」是合法
// 批次语义，交给调用方决定是否清空对账（baseline 域跳过空批次的 resolved）。
func decodeBaselineFindings(data []byte) ([]BaselinePluginFinding, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var findings []BaselinePluginFinding
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&findings); err != nil {
		return nil, errors.New("baseline findings payload is not valid JSON: " + err.Error())
	}
	for i := range findings {
		row := &findings[i]
		row.BaselineID = strings.TrimSpace(row.BaselineID)
		row.Title = strings.TrimSpace(row.Title)
		row.Engine = strings.ToLower(strings.TrimSpace(row.Engine))
		if row.BaselineID == "" || row.Title == "" || row.Engine == "" {
			return nil, errors.New("baseline finding requires baseline_id, title and engine")
		}
		if row.Engine != "oscap" && row.Engine != "lynis" {
			return nil, errors.New("baseline finding engine must be oscap or lynis")
		}
		row.Severity = severityWord(row.Severity)
	}
	return findings, nil
}

// severityWord 归一扫描器严重度词；未知值落 UNKNOWN 不拒收。
func severityWord(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CRITICAL":
		return "CRITICAL"
	case "HIGH":
		return "HIGH"
	case "MEDIUM", "MODERATE":
		return "MEDIUM"
	case "LOW":
		return "LOW"
	}
	return "UNKNOWN"
}

// decodeTypedItems 解析一份 data 字节（单 JSON 对象或对象数组）并逐条按
// 契约校验归一化。
func decodeTypedItems(data []byte, dataType int) ([]TypedItem, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errors.New("plugin data is not valid JSON: " + err.Error())
	}
	var objs []map[string]any
	switch typed := v.(type) {
	case map[string]any:
		objs = append(objs, typed)
	case []any:
		for _, item := range typed {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("plugin data array items must be JSON objects")
			}
			objs = append(objs, obj)
		}
	default:
		return nil, errors.New("plugin data must be a JSON object or array")
	}
	out := make([]TypedItem, 0, len(objs))
	for _, obj := range objs {
		item, err := normalizeTypedItem(obj, dataType)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// normalizeTypedItem 按类型校验并归一化单条遥测。
func normalizeTypedItem(obj map[string]any, dataType int) (TypedItem, error) {
	item := TypedItem{Raw: mustJSON(obj), Labels: labelsOf(obj)}
	item.Kind, _ = obj["kind"].(string)
	item.Unit, _ = obj["unit"].(string)
	item.ObservedAt, _ = obj["observed_at"].(string)
	item.Source, _ = obj["source"].(string)
	item.ResourceID, _ = obj["resource_id"].(string)
	item.ArtifactRef, _ = obj["artifact_ref"].(string)

	kind, ok := bpfevent.KindOf(item.Kind)
	if !ok {
		return TypedItem{}, &bpfevent.Error{Code: "unknown_kind", Msg: "kind 不在共享命名表内"}
	}
	if !bpfevent.ValidObservedAt(item.ObservedAt) {
		return TypedItem{}, &bpfevent.Error{Code: "bad_observed_at", Msg: "observed_at 需为 RFC3339 UTC"}
	}
	// 批次信封的 unit 与事件同规则：必须与 kind 绑定单位一致。
	if item.Unit != "" && item.Unit != kind.Unit {
		return TypedItem{}, &bpfevent.Error{Code: "unit_mismatch", Msg: "unit 与 kind 的单位不一致"}
	}
	item.Unit = kind.Unit

	if dataType == DataTypeBPFHistogram {
		histogram := obj
		if raw, ok := obj["histogram"].(map[string]any); ok {
			// 允许 {histogram:{buckets:...}} 的批次信封形态（与黄金向量
			// histogram_batches 的结构一致）。
			histogram = raw
		}
		buckets, err := bpfevent.HistogramBucketsOf(histogram)
		if err != nil {
			return TypedItem{}, err
		}
		summary, err := bpfevent.HistogramSummaryOf(histogram)
		if err != nil {
			return TypedItem{}, err
		}
		item.IsHistogram = true
		item.Buckets = buckets
		item.Summaries = bpfevent.HistogramSummariesOf(histogram)
		item.P50, item.P99 = summary.P50, summary.P99
		return item, nil
	}

	// 内核事件：标准事件校验（schema/value/labels 等全部字段规则）。
	if err := bpfevent.ValidateEventMap(obj); err != nil {
		return TypedItem{}, err
	}
	value, _ := numericOf(obj["value"])
	item.Value = value
	return item, nil
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return raw
}

func labelsOf(obj map[string]any) map[string]any {
	labels, _ := obj["labels"].(map[string]any)
	return labels
}

func numericOf(v any) (float64, bool) {
	switch typed := v.(type) {
	case json.Number:
		f, err := typed.Float64()
		return f, err == nil
	case float64:
		return typed, true
	default:
		return 0, false
	}
}

type typedShell struct {
	plugin      string
	version     string
	dataType    int
	attr        map[string]string
	dataEntries [][]byte
}

// parseShell 解析 PluginData 外壳（字段号与旧 plugin.proto 一致）：
// plugin=1 / version=2 / attr=4 / data_type=10 / data=11（repeated bytes）。
// bpf 类型的 data 是 JSON 文本，不能走 MetricsData 解析，这里保留原始字节。
func parseShell(payload []byte) (typedShell, error) {
	out := typedShell{attr: map[string]string{}, dataType: DataTypeUnspecified}
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return out, errors.New("invalid plugin tag")
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return out, errors.New("invalid plugin name")
			}
			out.plugin = string(value)
			payload = payload[m:]
		case number == 2 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return out, errors.New("invalid plugin version")
			}
			out.version = string(value)
			payload = payload[m:]
		case number == 4 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return out, errors.New("invalid plugin attr")
			}
			key, val := decodeMapEntry(value)
			if key != "" {
				out.attr[key] = val
			}
			payload = payload[m:]
		case number == 10 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return out, errors.New("invalid data type")
			}
			out.dataType = int(value)
			payload = payload[m:]
		case number == 11 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return out, errors.New("invalid plugin data")
			}
			out.dataEntries = append(out.dataEntries, value)
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return out, errors.New("invalid plugin field")
			}
			payload = payload[m:]
		}
	}
	return out, nil
}

func decompress(raw []byte) ([]byte, bool, error) {
	if len(raw) == 0 {
		return nil, false, errors.New("empty plugin payload")
	}
	const maxDecodedBytes = 32 << 20
	if len(raw) > maxDecodedBytes {
		return nil, false, errors.New("plugin payload too large")
	}
	if reader, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
		data, readErr := io.ReadAll(io.LimitReader(reader, maxDecodedBytes+1))
		_ = reader.Close()
		if readErr != nil {
			return nil, false, readErr
		}
		if len(data) == 0 || len(data) > maxDecodedBytes {
			return nil, false, errors.New("invalid decompressed plugin size")
		}
		return data, true, nil
	}
	return raw, false, nil
}
