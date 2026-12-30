package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSuccessfulLatencyAndCounters(t *testing.T) {
	r := newRecorder()
	r.windowStart = time.Now()
	r.bucket = time.Minute
	const class = "dispatch/pull"
	for _, err := range []error{httpStatus(429), context.DeadlineExceeded, errors.New("business")} {
		if got := r.measure(class, func() error { return err }); got != err {
			t.Fatal(got)
		}
	}
	if _, ok := r.curve(time.Minute)[0].P99NS[class]; ok {
		t.Fatal("failure-only percentile")
	}
	if err := r.measure(class, func() error { time.Sleep(time.Millisecond); return nil }); err != nil {
		t.Fatal(err)
	}
	row := r.rows(time.Second)[3]
	if row.Class != class || row.Errors != 3 || row.Timeouts != 1 || row.Limited != 1 || row.Pass ||
		row.P50 != row.P99 || row.P50 < time.Millisecond || row.QPS != 4 || row.SuccessQPS != 1 || row.ErrorRate != 0.75 {
		t.Fatalf("wrong successful denominator or outcome: %+v", row)
	}
	b := r.curve(time.Minute)[0]
	if b.Requests != 4 || b.ByClass[class] != 4 || b.Failures[class] != 3 || b.P99NS[class] != int64(row.P99) {
		t.Fatalf("curve: %+v", b)
	}
	if percentile([]time.Duration{1, 2, 3}, 0.99) != 3 {
		t.Fatal("nearest rank")
	}
}

func TestMetricsNeedEvidence(t *testing.T) {
	base := "app_audit_queue_depth 0\napp_audit_queue_dropped_total 3\ngo_goroutines 90\n"
	if _, err := parseMetrics(queueSample{}, base); err == nil {
		t.Fatal("missing RSS reported as zero")
	}
	q, err := parseMetrics(queueSample{}, base+`process_resident_memory_bytes 1.2e+06
bpf_telemetry_items_total{result="accepted",type="histogram"} 9
bpf_telemetry_items_total{result="duplicate",type="histogram"} 1
bpf_telemetry_items_total{result="stale",type="histogram"} 2
`)
	if err != nil || q.AuditDropped != 3 || q.ResidentBytes != 1200000 || q.BPFTelemetryItems != 12 ||
		q.Accepted != 9 || q.Duplicates != 1 || q.Stale != 2 {
		t.Fatalf("sample=%+v err=%v", q, err)
	}
}

func TestIsolatedIdentities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("wrote to populated inventory")
		}
		_, _ = fmt.Fprint(w, `{"data":{"list":[{"id":123}],"total":1}}`)
	}))
	defer srv.Close()
	if _, err := newAPI(srv.URL).newProject(); err == nil {
		t.Fatal("nonempty deployment accepted")
	}
	s := setupResult{nodes: []agentRef{{ID: 1, token: "private"}, {ID: 1}}}
	if s.validate(true) == nil || s.validate(false) == nil {
		t.Fatal("duplicate id")
	}
	s.nodes[1].ID = 2
	if s.validate(true) == nil {
		t.Fatal("missing token")
	}
	s.nodes[1].token = "private2"
	data, err := json.Marshal(s)
	if err != nil || strings.Contains(string(data), "private") || s.validate(true) != nil {
		t.Fatal("invalid credential handling")
	}
}

func TestOnlyAcknowledgeThisSimulation(t *testing.T) {
	var results atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Agent-Token") != "node-7" {
			t.Error("not a node identity")
		}
		switch r.URL.Path {
		case "/api/v1/agents/7/ops-tasks":
			_, _ = fmt.Fprint(w, `{"data":{"list":[
                {"target_id":1,"task_id":10,"attempt_id":1,"action":"config_fetch","payload":{"simulation":"foreign"}},
                {"target_id":2,"task_id":11,"attempt_id":1,"action":"restart","payload":{"simulation":"current"}},
                {"target_id":3,"task_id":12,"attempt_id":2,"action":"config_fetch","payload":{"simulation":"current"}}]}}`)
		case "/api/v1/agents/7/ops-tasks/3/result":
			results.Add(1)
			_, _ = fmt.Fprint(w, `{"code":0}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	a := newAPI(srv.URL)
	a.agentToken = "node-7"
	l := &taskLedger{Run: "current"}
	pullTasks(a, newRecorder(), l, 7, "/api/v1/agents/7/")
	if results.Load() != 1 || len(l.Receipts) != 3 || l.Receipts[0].Accepted || l.Receipts[1].Accepted ||
		l.Receipts[2] != (receipt{12, 2, 7, 3, true}) {
		t.Fatal("incorrect accounting", l.Receipts)
	}
}
