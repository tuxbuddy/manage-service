// Package otelexport 实现指标与内核事件的 OpenTelemetry 语义导出
// （manage-service#39）：metric_samples 与 bpf_kernel_events 按映射表转成
// OTLP/HTTP protobuf（/v1/metrics、/v1/logs）周期导出。
//
// 三条口径（docs/OTEL_EXPORT.md 展开）：
//   - 主机与 Agent 指标名与 Prometheus 导出面**逐字一致**（判据 2，避免双口径）：
//     映射表的 Name 取自 manage-agent internal/metrics 的 Prometheus 面
//     （sources.go hostMetricDescs / process.go desc*），未登记的样本名
//     不进导出面并计数。os-monitor 容器指标使用插件原名与单位；
//   - 内核事件与 Evidence Contract 的 kind **1:1**（判据 1）：日志记录
//     event.name = kind，不引入第二套事件语义；
//   - 缺省关闭（Enabled=false → New 返回 nil，bootstrap 不拉起协程，零
//     行为变化）；开启后有界队列 + 背压（队列满丢批并计数），导出
//     best-effort 不阻断摄取主链路。
package otelexport

import (
	"fmt"
	"strconv"
	"strings"

	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"

	bpfevent "github.com/tuxbuddy/manage-service/internal/app/bpfevent"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ScopeName 是 OTLP instrumentation scope 名（导出面身份）。
const ScopeName = "io.tuxbuddy.manage-service.telemetry"

// ServiceNameAttr 是资源属性 service.name 的固定值（导出方 = 控制面）。
const ServiceNameAttr = "manage-service"

// metricDef 是一条已登记指标的 OTel 定义。
type metricDef struct {
	// Name 是 OTel 指标名，取自 Agent Prometheus 面或 os-monitor 插件。
	Name string
	// Unit 是 OTLP 单位（UCUM 简写：% / By / s；空串 = 无单位）。
	Unit string
	// Counter true = 单调累加（OTLP Sum, is_monotonic=true），false = Gauge。
	Counter bool
	// Scale 值换算系数（与 Prometheus 面 hostValue 同口径：KB → bytes）。
	Scale float64
	// FixedAttrs 额外的固定属性（与 Prometheus 面标签语义对齐）。
	FixedAttrs map[string]string
}

// promFace 是样本名 → OTel/Prometheus 规范名映射表（判据 2 的真相源）。
//
// 每一项都与 manage-agent 的 Prometheus 导出面逐字对应：
//   - 主机指标：internal/metrics/sources.go hostMetricDescs
//     （Namespace="manage_agent"，KB→bytes 换算与 hostValue 一致，
//     counter 判定与 hostCounter 一致）；
//   - agent 自身指标：internal/metrics/process.go desc*（SelfSamples
//     上报的样本名）与 sources.go 的 telemetry/outbox/command desc。
//
// 未登记的样本名（topk.*、第三方插件指标等）不进导出面——与 Prometheus
// 面「未登记的样本名不进入指标面」同一口径，丢弃并计数。
var promFace = map[string]metricDef{
	// 主机指标（hostMetricDescs）。
	"cpu_usage":     {Name: "manage_agent_host_cpu_usage_percent", Unit: "%"},
	"load1":         {Name: "manage_agent_host_load1"},
	"load5":         {Name: "manage_agent_host_load5"},
	"load15":        {Name: "manage_agent_host_load15"},
	"mem_total_kb":  {Name: "manage_agent_host_mem_total_bytes", Unit: "By", Scale: 1024},
	"mem_used_kb":   {Name: "manage_agent_host_mem_used_bytes", Unit: "By", Scale: 1024},
	"mem_usage":     {Name: "manage_agent_host_mem_usage_percent", Unit: "%"},
	"disk_total_kb": {Name: "manage_agent_host_disk_total_bytes", Unit: "By", Scale: 1024},
	"disk_used_kb":  {Name: "manage_agent_host_disk_used_bytes", Unit: "By", Scale: 1024},
	"disk_usage":    {Name: "manage_agent_host_disk_usage_percent", Unit: "%"},
	"net_rx_bytes":  {Name: "manage_agent_host_net_rx_bytes_total", Unit: "By", Counter: true},
	"net_tx_bytes":  {Name: "manage_agent_host_net_tx_bytes_total", Unit: "By", Counter: true},
	"cpu_count":     {Name: "manage_agent_host_cpu_count"},
	// agent 自身进程指标（process.go descAgent*）。
	"agent_goroutines":     {Name: "manage_agent_agent_goroutines"},
	"agent_uptime_seconds": {Name: "manage_agent_agent_uptime_seconds", Unit: "s"},
	"agent_mem_used_bytes": {Name: "manage_agent_agent_mem_used_bytes", Unit: "By"},
	"agent_cpu_percent":    {Name: "manage_agent_agent_cpu_percent", Unit: "%"},
	// agent 遥测管道自监控（sources.go descTelemetry*/descOutbox*/descCommand*）。
	"agent_telemetry_dropped_total": {Name: "manage_agent_telemetry_dropped_total", Counter: true},
	"agent_telemetry_spool_items":   {Name: "manage_agent_telemetry_spool_items"},
	"agent_telemetry_spool_bytes":   {Name: "manage_agent_telemetry_spool_bytes", Unit: "By"},
	"agent_outbox_pending": {Name: "manage_agent_outbox_entries",
		FixedAttrs: map[string]string{"state": "pending"}},
	"agent_command_queue_depth": {Name: "manage_agent_command_queue_depth"},
}

// metricDefOf 查样本名的 OTel 定义；未登记返回 (zero, false)。
func metricDefOf(sample string) (metricDef, bool) {
	if def, ok := promFace[sample]; ok {
		return def, true
	}
	def, ok := containerFace[sample]
	return def, ok
}

// severityMap 是内核事件 severity 字符串 → OTLP SeverityNumber 的映射
// （未知值按 info 处理，severity_text 保留原串）。
var severityMap = map[string]logsv1.SeverityNumber{
	"info":     logsv1.SeverityNumber_SEVERITY_NUMBER_INFO,
	"warning":  logsv1.SeverityNumber_SEVERITY_NUMBER_WARN,
	"error":    logsv1.SeverityNumber_SEVERITY_NUMBER_ERROR,
	"critical": logsv1.SeverityNumber_SEVERITY_NUMBER_FATAL,
}

// severityOf 返回 OTLP (severity_number, severity_text)。
func severityOf(raw string) (logsv1.SeverityNumber, string) {
	text := strings.ToLower(strings.TrimSpace(raw))
	if text == "" {
		text = "info"
	}
	if n, ok := severityMap[text]; ok {
		return n, text
	}
	return logsv1.SeverityNumber_SEVERITY_NUMBER_INFO, text
}

// resourceAttrKeys 是资源属性键（与 docs/OTEL_EXPORT.md 映射表一致）。
const (
	attrHostName     = "host.name"
	attrHostIP       = "host.ip"
	attrServiceName  = "service.name"
	attrAgentID      = "tuxbuddy.agent.id"
	attrResourceID   = "tuxbuddy.resource.id"
	attrEventName    = "event.name"
	attrEventValue   = "event.value"
	attrEventUnit    = "event.unit"
	attrAgentIDLabel = "agent_id"
	attrQuality      = "quality"
	maxLabelAttrs    = 32  // 单条日志/指标点的标签属性上限（有界）
	maxAttrKeyLen    = 64  // 属性键长度上限
	maxAttrValueLen  = 256 // 属性值长度上限
)

// kv 构造 OTLP 键值对（键值超限截断，防单条记录无界膨胀）。
func kv(key, value string) *commonv1.KeyValue {
	if len(key) > maxAttrKeyLen {
		key = key[:maxAttrKeyLen]
	}
	if len(value) > maxAttrValueLen {
		value = value[:maxAttrValueLen]
	}
	return &commonv1.KeyValue{
		Key: key,
		Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{
			StringValue: value,
		}},
	}
}

// kvDouble 构造双数值属性。
func kvDouble(key string, value float64) *commonv1.KeyValue {
	if len(key) > maxAttrKeyLen {
		key = key[:maxAttrKeyLen]
	}
	return &commonv1.KeyValue{
		Key: key,
		Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_DoubleValue{
			DoubleValue: value,
		}},
	}
}

// resourceAttrs 构造节点资源属性（映射表：agent 资产 → host.* /
// tuxbuddy.*；hostNameOverride 非空时优先作为 host.name，对应事件行
// resource_id 语义——节点侧以主机名作为 resource_id）。
func resourceAttrs(agent *model.Agent, hostNameOverride string) []*commonv1.KeyValue {
	if agent == nil {
		return []*commonv1.KeyValue{kv(attrServiceName, ServiceNameAttr)}
	}
	out := make([]*commonv1.KeyValue, 0, 5)
	hostName := hostNameOverride
	if hostName == "" {
		hostName = agent.Hostname
	}
	if hostName != "" {
		out = append(out, kv(attrHostName, hostName))
	}
	if agent.IP != "" {
		out = append(out, kv(attrHostIP, agent.IP))
	}
	out = append(out,
		kv(attrServiceName, ServiceNameAttr),
		kv(attrAgentID, strconv.FormatUint(agent.ID, 10)))
	if agent.AgentUUID != "" {
		out = append(out, kv(attrResourceID, agent.AgentUUID))
	}
	return out
}

// labelAttrs 把标签集转成 OTLP 属性（键白名单外同样透传，但受条数与
// 长度上限约束；CRI 富化的 pod/container 标签按 OTel 语义键改名）。
func labelAttrs(labels map[string]any) []*commonv1.KeyValue {
	if len(labels) == 0 {
		return nil
	}
	// OTel 语义键改名表（节点侧 CRI 富化键 → OTel resource/attribute 键）。
	rename := map[string]string{
		"pod_name":     "k8s.pod.name",
		"pod_uid":      "k8s.pod.uid",
		"namespace":    "k8s.namespace.name",
		"container_id": "container.id",
	}
	out := make([]*commonv1.KeyValue, 0, len(labels))
	for key, raw := range labels {
		if len(out) >= maxLabelAttrs {
			break
		}
		if target, ok := rename[key]; ok {
			key = target
		}
		switch v := raw.(type) {
		case string:
			out = append(out, kv(key, v))
		case bool:
			out = append(out, kv(key, strconv.FormatBool(v)))
		case float64:
			out = append(out, kvDouble(key, v))
		case int:
			out = append(out, kvDouble(key, float64(v)))
		case int64:
			out = append(out, kvDouble(key, float64(v)))
		case uint32:
			out = append(out, kvDouble(key, float64(v)))
		case uint64:
			out = append(out, kvDouble(key, float64(v)))
		default:
			out = append(out, kv(key, trimString(raw)))
		}
	}
	return out
}

// trimString 把任意值转字符串（json.Number / nil 等走这里；引号与空白
// 收敛，长度上限由 kv 统一截断）。
func trimString(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	default:
		return strings.TrimSpace(strings.Trim(fmt.Sprintf("%v", s), `"`))
	}
}

// parseTags 把指标面 tags（k=v,k=v）解析为属性集（与指标面 encodeTags
// 同格式；条数与长度受 labelAttrs 上限约束）。
func parseTags(raw string) []*commonv1.KeyValue {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	labels := map[string]any{}
	for _, pair := range strings.Split(raw, ",") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		labels[key] = strings.TrimSpace(value)
	}
	return labelAttrs(labels)
}

// kindIsRegistered 判定事件 kind 是否在共享命名表内（Evidence Contract
// 对齐；摄取侧已校验，这里为导出面兜底——未登记 kind 不导出并计数）。
func kindIsRegistered(kind string) bool {
	_, ok := bpfevent.KindOf(kind)
	return ok
}
