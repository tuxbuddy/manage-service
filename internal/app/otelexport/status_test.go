package otelexport

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	collectorlogsv1 "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestOperationalStatusAndPartialOTLP(t *testing.T) {
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })
	New(conf.OTelExportConfig{})
	if Current(false).State != "disabled" {
		t.Fatal("wrong default")
	}
	cfg := conf.OTelExportConfig{Enabled: true, Endpoint: "invalid-collector", QueueSize: 1}
	New(cfg)
	if Current(true).State != "invalid_config" {
		t.Fatal("invalid endpoint")
	}
	cfg.Endpoint = "https://example.test"
	conf.GlobalConfig.ClickHouse.URL = "http://ch.invalid"
	New(cfg)
	if Current(false).State != "unsupported_storage" {
		t.Fatal("misreported ClickHouse")
	}
	conf.GlobalConfig.ClickHouse.URL = ""
	newExportEnv(t)
	partial, _ := proto.Marshal(&collectormetricsv1.ExportMetricsServiceResponse{PartialSuccess: &collectormetricsv1.ExportMetricsPartialSuccess{RejectedDataPoints: 1}})
	logs, _ := proto.Marshal(&collectorlogsv1.ExportLogsServiceResponse{PartialSuccess: &collectorlogsv1.ExportLogsPartialSuccess{RejectedLogRecords: 1}})
	if checkResponse("/v1/logs", logs) == nil || checkResponse("/v1/metrics", partial) == nil {
		t.Fatal("partial response counted as full acceptance")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "metrics") {
			_, _ = w.Write(partial)
			return
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	cfg.Endpoint = server.URL + "/secret"
	exp := New(cfg)
	exp.enqueue(job{signal: signalMetrics, path: "/v1/metrics", rows: 4})
	exp.enqueue(job{signal: signalMetrics, path: "/v1/metrics", rows: 3})
	if v := Current(true); v.State != "degraded" || v.Stats.Dropped != 3 || v.Stats.Queued != 1 {
		t.Fatalf("missing drop %+v", v)
	}
	go exp.worker(t.Context())
	until := time.Now().Add(5 * time.Second)
	for Current(true).Stats.Failed != 4 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	if Current(false).FailureStage != "post" {
		t.Fatalf("missing failure %+v", Current(false))
	}
	exp.enqueue(job{signal: signalLogs, path: "/v1/logs", rows: 2})
	for Current(true).Stats.Logs != 2 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	view := Current(true)
	if view.State != "exporting" || view.LastAccepted == nil || view.LastFailure == nil || view.Stats.Logs != 2 || view.Stats.Metrics != 0 {
		t.Fatalf("bad recovery %+v", view)
	}
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), server.URL) || Current(false).Stats != nil {
		t.Fatal("operational detail leaked")
	}
}
