// hook.go 类型化遥测的装配缝：plugindata 按 data_type 分流后把 41/42 条目
// 委托给 bpftelemetry 处理。用接口注入而不是直接依赖，避免
// plugindata ↔ bpftelemetry 循环引用（bpftelemetry 需要复用本包的
// TypedPayload 解码产物）。生产装配点在 internal/app/services.Init。
package plugindata

import (
	"context"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	ekitmetrics "github.com/oekit/metrics"
)

// TypedIngestHandler 处理一次类型化遥测上报（data_type 41 直方图 / 42 内核事件）。
type TypedIngestHandler interface {
	IngestTyped(ctx context.Context, agentID uint64, payload *TypedPayload) (int, error)
}

var (
	typedHandlerMu sync.RWMutex
	typedHandler   TypedIngestHandler
)

// SetTypedHandler 装配类型化遥测委托（进程内一次；测试可换装）。
func SetTypedHandler(handler TypedIngestHandler) {
	typedHandlerMu.Lock()
	defer typedHandlerMu.Unlock()
	typedHandler = handler
}

func typedIngestHandler() TypedIngestHandler {
	typedHandlerMu.RLock()
	defer typedHandlerMu.RUnlock()
	return typedHandler
}

// unknownDataTypeCounter 未知 data_type 计数（issue #8 验收第 4 条）：
// 明确拒绝并计数，不静默落脏数据。具体 data_type 数值只进错误文案，
// 不做 label（用户输入防序列爆炸）。
var unknownDataTypeCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "plugin_data_unknown_data_type_total",
	Help: "PluginData payloads rejected for unsupported data_type",
})

var registerUnknownCounterOnce sync.Once

func countUnknownDataType() {
	registerUnknownCounterOnce.Do(func() {
		ekitmetrics.Registry.MustRegister(unknownDataTypeCounter)
	})
	unknownDataTypeCounter.Inc()
}

// VulnFindingsHandler 处理一次漏洞插件发现上报（data_type 44，
// manage-agent#123 vuln-scanner）。返回入库（含对账 resolved）条数。
type VulnFindingsHandler func(ctx context.Context, agentID uint64,
	findings []VulnPluginFinding) (int, error)

var (
	vulnFindingsHandlerMu sync.RWMutex
	vulnFindingsHandler   VulnFindingsHandler
)

// SetVulnFindingsHandler 装配漏洞发现委托（生产装配点 services.Init；
// 测试可换装/复位 nil）。
func SetVulnFindingsHandler(handler VulnFindingsHandler) {
	vulnFindingsHandlerMu.Lock()
	defer vulnFindingsHandlerMu.Unlock()
	vulnFindingsHandler = handler
}

func vulnFindingsIngestHandler() VulnFindingsHandler {
	vulnFindingsHandlerMu.RLock()
	defer vulnFindingsHandlerMu.RUnlock()
	return vulnFindingsHandler
}

// BaselineFindingsHandler 处理一次基线插件发现上报（data_type 45，
// manage-agent#126 baseline-scanner）。attr 是 PluginData.Attr（插件以
// engine 标记本轮扫描引擎，空批次=该引擎全量清白）。返回入库（含对账
// resolved）条数。
type BaselineFindingsHandler func(ctx context.Context, agentID uint64,
	attr map[string]string, findings []BaselinePluginFinding) (int, error)

var (
	baselineFindingsHandlerMu sync.RWMutex
	baselineFindingsHandler   BaselineFindingsHandler
)

// SetBaselineFindingsHandler 装配基线发现委托（生产装配点 services.Init；
// 测试可换装/复位 nil）。
func SetBaselineFindingsHandler(handler BaselineFindingsHandler) {
	baselineFindingsHandlerMu.Lock()
	defer baselineFindingsHandlerMu.Unlock()
	baselineFindingsHandler = handler
}

func baselineFindingsIngestHandler() BaselineFindingsHandler {
	baselineFindingsHandlerMu.RLock()
	defer baselineFindingsHandlerMu.RUnlock()
	return baselineFindingsHandler
}
