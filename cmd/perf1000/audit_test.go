package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuditSnapshotIsNotInferredFromQueueDrops(t *testing.T) {
	t.Setenv("METRICS_TOKEN", "")
	const base = `# TYPE app_audit_queue_depth gauge
app_audit_queue_depth 0
app_audit_queue_dropped_total 0
go_goroutines 12
process_resident_memory_bytes 1024
`
	const metrics = base + `bpf_telemetry_items_total{result="accepted",type="histogram"} 9
bpf_telemetry_items_total{result="duplicate",type="histogram"} 2
bpf_telemetry_items_total{result="stale",type="histogram"} 1
app_audit_write_submitted_total 2e+01
app_audit_write_confirmed_total 12
app_audit_write_pending 3
app_audit_write_errors_total 2
app_audit_write_deferred_total 10
app_audit_write_recovered_total 4
app_audit_write_retry_pending 1
app_audit_write_unconfirmed_total 5
app_audit_write_retry_overflow_total 3
`
	scrape := func(body string) queueSample {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if _, err := fmt.Fprint(w, body); err != nil {
				t.Errorf("write metrics response: %v", err)
			}
		}))
		defer server.Close()
		s, err := newAPI(server.URL).scrapeMetrics()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	legacy := scrape(base)
	sample := scrape(metrics)
	if sample.BPFTelemetryItems != 12 || sample.Accepted != 9 || sample.Duplicates != 2 || sample.Stale != 1 {
		t.Fatalf("lost BPF counters alongside audit writes: %+v", sample)
	}
	if s := sample.AuditWrites; s == nil || s.HTTPDropped != 0 || s.Errors != 2 || s.Recovered != 4 || s.RetryPending != 1 || s.Unconfirmed != 5 || s.RetryOverflow != 3 {
		t.Fatalf("bad sample %+v", s)
	}
	for _, bad := range []queueSample{legacy, scrape(strings.Replace(metrics, "confirmed_total 12", "confirmed_total 11", 1)), scrape(strings.Replace(metrics, "errors_total 2", "errors_total NaN", 1))} {
		q := summarizeSamples([]queueSample{sample, bad}, sample)
		if q.AuditWriteSamples != 1 || q.AuditWrites != nil {
			t.Fatalf("incomplete sample concealed: %+v", q)
		}
	}
	q := summarizeSamples([]queueSample{legacy, sample}, legacy)
	if q.AuditWrites != sample.AuditWrites || q.AuditWriteSamples != 1 || q.Samples != 2 {
		t.Fatal("missing last sample or coverage")
	}
}
