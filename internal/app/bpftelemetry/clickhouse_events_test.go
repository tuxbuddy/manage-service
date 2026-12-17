package bpftelemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// eventFakeCH 模拟 ClickHouse HTTP：记录语句与写入行，支持事件幂等查询与 FINAL 查询。
type eventFakeCH struct {
	mu     sync.Mutex
	sqls   []string
	bodies []string
	rows   []map[string]any
}

func (f *eventFakeCH) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sqls = append(f.sqls, q)
		if len(body) > 0 {
			f.bodies = append(f.bodies, string(body))
		}
		switch {
		case strings.HasPrefix(q, "INSERT INTO"):
			for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
				if strings.TrimSpace(line) == "" {
					continue
				}
				var row map[string]any
				if err := json.Unmarshal([]byte(line), &row); err == nil {
					f.rows = append(f.rows, row)
				}
			}
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(q, "SELECT DISTINCT event_id"):
			data := make([]map[string]any, 0, len(f.rows))
			for _, row := range f.rows {
				data = append(data, map[string]any{"event_id": row["event_id"]})
			}
			raw, _ := json.Marshal(map[string]any{"data": data})
			_, _ = w.Write(raw)
		case strings.HasPrefix(q, "SELECT event_id"):
			data := make([]map[string]any, 0, len(f.rows))
			for i := len(f.rows) - 1; i >= 0; i-- {
				data = append(data, f.rows[i])
			}
			raw, _ := json.Marshal(map[string]any{"data": data})
			_, _ = w.Write(raw)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *eventFakeCH) queries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sqls...)
}

func (f *eventFakeCH) has(sub string) bool {
	for _, q := range f.queries() {
		if strings.Contains(q, sub) {
			return true
		}
	}
	return false
}

func (f *eventFakeCH) rowCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows)
}

// TestKernelEventsClickHousePrimary 覆盖 CH 主存储路径：批量写入、按
// event_id 幂等去重、查询回读（FINAL）与字段完整性。
func TestKernelEventsClickHousePrimary(t *testing.T) {
	agentID, _ := newBPFTestEnv(t)
	if conf.GlobalConfig == nil {
		conf.GlobalConfig = &conf.Config{}
	}
	conf.GlobalConfig.BPFTelemetry.RetentionHours = 720

	fake := &eventFakeCH{}
	srv := fake.start(t)
	mirror, err := newClickHouseMirror(srv.URL, "telemetry_db", "default", "")
	if err != nil {
		t.Fatalf("newClickHouseMirror: %v", err)
	}
	if !fake.has("CREATE DATABASE IF NOT EXISTS telemetry_db") {
		t.Error("database ensure statement missing")
	}
	if !fake.has("ORDER BY (agent_id, kind, observed_at, event_id)") {
		t.Errorf("event table order key missing: %v", fake.queries())
	}
	if !fake.has("labels_json String") || !fake.has("artifact_ref String") ||
		!fake.has("plugin String") || !fake.has("agent_version String") {
		t.Errorf("event table column parity missing: %v", fake.queries())
	}

	svc := NewService()
	svc.ch = mirror
	ctx := context.Background()
	observed := time.Now().UTC().Add(-1 * time.Minute).Truncate(time.Second)
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", Version: "2.0.0",
		DataType: plugindata.DataTypeBPFKernelEvent,
		Items:    []plugindata.TypedItem{kernelEventItem(t, rfc3339(observed))},
	}
	inserted, err := svc.IngestTyped(ctx, agentID, payload)
	if err != nil || inserted != 1 {
		t.Fatalf("first ingest = %d err=%v", inserted, err)
	}
	// 同一事件重试：CH 已有 event_id → 判重且不再写入新行。
	inserted, err = svc.IngestTyped(ctx, agentID, payload)
	if err != nil || inserted != 0 {
		t.Fatalf("duplicate ingest = %d err=%v, want 0", inserted, err)
	}
	if fake.rowCount() != 1 {
		t.Fatalf("clickhouse rows = %d, want 1", fake.rowCount())
	}
	if !fake.has("SELECT DISTINCT event_id") {
		t.Error("dedupe query missing")
	}

	events, err := svc.KernelEventsForAgents(ctx, []uint64{agentID}, "memory.oom",
		observed.Add(-time.Second), observed.Add(time.Second), 10)
	if err != nil {
		t.Fatalf("KernelEventsForAgents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	got := events[0]
	if got.EventID == "" || got.AgentID != agentID || got.Kind != "memory.oom" ||
		got.Severity != "critical" || got.Plugin != "ebpf_sensor" ||
		got.AgentVersion != "2.0.0" || got.Quality != "valid" || got.Source == "" {
		t.Fatalf("event fields mismatch: %+v", got)
	}
	if !strings.Contains(got.LabelsJSON, "python3") || !strings.Contains(got.PayloadJSON, "memory.oom") {
		t.Fatalf("labels/payload lost: labels=%q payload=%q", got.LabelsJSON, got.PayloadJSON)
	}
	if !got.ObservedAt.Equal(observed) {
		t.Fatalf("observed_at = %v, want %v", got.ObservedAt, observed)
	}
	if !fake.has("FINAL WHERE") {
		t.Errorf("query must use FINAL and filters: %v", fake.queries())
	}
}

// TestClickHouseQueryEventsFilters 覆盖过滤条件拼装（agent 集合/类型/级别/质量/时间）。
func TestClickHouseQueryEventsFilters(t *testing.T) {
	withRetention(t, 720)
	fake := &eventFakeCH{}
	srv := fake.start(t)
	mirror, err := newClickHouseMirror(srv.URL, "telemetry_db", "default", "")
	if err != nil {
		t.Fatalf("newClickHouseMirror: %v", err)
	}
	from := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	if _, err := mirror.QueryEvents(context.Background(), dao.EventFilter{
		AgentIDs: []uint64{1, 2}, Kind: "cpu.throttling", Severity: "warning",
		Quality: "valid", ResourceID: "res-1", From: from, To: to, Limit: 10,
	}); err != nil {
		t.Fatalf("QueryEvents: %v", err)
	}
	q := fake.queries()[len(fake.queries())-1]
	for _, want := range []string{
		"agent_id IN (1,2)", "kind = 'cpu.throttling'", "severity = 'warning'",
		"quality = 'valid'", "resource_id = 'res-1'",
		"observed_at >= toDateTime64('2026-12-17 10:00:00.000', 3)",
		"observed_at <= toDateTime64('2026-12-17 11:00:00.000', 3)",
		"ORDER BY observed_at DESC, event_id DESC LIMIT 10 FORMAT JSON",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query missing %q: %s", want, q)
		}
	}
}
