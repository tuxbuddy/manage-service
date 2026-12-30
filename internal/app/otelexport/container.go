package otelexport

import (
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// os-monitor/collector/container emits window gauges. Do not turn rx/tx
// deltas into monotonic counters, convert percentages a second time or
// accidentally merge two containers when a sample loses its identity.
var containerFace = map[string]metricDef{
	"container_cpu_throttled":  {Name: "container_cpu_throttled", Unit: "%"},
	"container_cpu_usage":      {Name: "container_cpu_usage", Unit: "%"},
	"container_mem_used":       {Name: "container_mem_used", Unit: "By"},
	"container_mem_limit":      {Name: "container_mem_limit", Unit: "By"},
	"container_rx_bytes":       {Name: "container_rx_bytes", Unit: "By"},
	"container_tx_bytes":       {Name: "container_tx_bytes", Unit: "By"},
	"container_rx_dropped":     {Name: "container_rx_dropped", Unit: "{packet}"},
	"container_tx_dropped":     {Name: "container_tx_dropped", Unit: "{packet}"},
	"container_series_dropped": {Name: "container_series_dropped", Unit: "{series}"},
}

func perInterface(name string) bool {
	switch name {
	case "container_rx_bytes", "container_tx_bytes", "container_rx_dropped", "container_tx_dropped":
		return true
	}
	return false
}

func definitionFor(row *model.MetricSample) (metricDef, bool) {
	def, ok := metricDefOf(row.Metric)
	if !ok {
		return metricDef{}, false
	}
	if _, plugin := containerFace[row.Metric]; plugin && row.Metric != "container_series_dropped" {
		if metricsvc.TargetValue(row.Tags, "container_id") == "" || (perInterface(row.Metric) && metricsvc.TargetValue(row.Tags, "name") == "") {
			return metricDef{}, false
		}
	}
	return def, true
}

func containerAttrs(row *model.MetricSample) []*commonv1.KeyValue {
	if row.Metric == "container_series_dropped" {
		return nil
	}
	attrs := []*commonv1.KeyValue{kv("container.id", metricsvc.TargetValue(row.Tags, "container_id"))}
	for _, pair := range [][2]string{{"pod_uid", "k8s.pod.uid"}, {"container_runtime", "container.runtime"}, {"container_qos", "tuxbuddy.container.qos"}} {
		if v := metricsvc.TargetValue(row.Tags, pair[0]); v != "" {
			attrs = append(attrs, kv(pair[1], v))
		}
	}
	if perInterface(row.Metric) {
		attrs = append(attrs, kv("network.interface.name", metricsvc.TargetValue(row.Tags, "name")))
	}
	return attrs
}
