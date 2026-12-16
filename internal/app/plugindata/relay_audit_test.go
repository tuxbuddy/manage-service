package plugindata

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func relayOpenMap(trace, result string, duration, bytes int64) map[string]any {
	return map[string]any{
		"trace_id": trace, "node_id": "/a", "origin": "/a", "target": "/a/b",
		"service": "http", "result": result, "duration_ms": duration, "bytes": bytes,
		"observed_at": "2026-12-16T00:00:00Z",
	}
}

func TestDecodeTypedRelayOpenEvents(t *testing.T) {
	batch, _ := json.Marshal([]map[string]any{
		relayOpenMap("t1", "ok", 12, 34),
		relayOpenMap("t2", "denied", 0, 0),
	})
	typed, err := DecodeTyped(buildPluginData("relay", DataTypeRelayOpenEvent, batch))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if typed == nil || typed.DataType != DataTypeRelayOpenEvent || len(typed.RelayOpenEvents) != 2 {
		t.Fatalf("typed = %+v", typed)
	}
	if typed.RelayOpenEvents[0].TraceID != "t1" || typed.RelayOpenEvents[1].Result != "denied" {
		t.Fatalf("events = %+v", typed.RelayOpenEvents)
	}
	badCases := []map[string]any{
		{"origin": "", "target": "/a/b", "service": "http", "result": "ok"},
		{"origin": "/a", "target": "/a/b", "service": "http", "result": "weird"},
		{"origin": "/a", "target": "/a/b", "service": "http", "result": "ok", "duration_ms": -1},
	}
	for _, bad := range badCases {
		raw, _ := json.Marshal(bad)
		if _, err := DecodeTyped(buildPluginData("relay", DataTypeRelayOpenEvent, raw)); err == nil {
			t.Fatalf("invalid relay open event accepted: %s", raw)
		}
	}
}

func TestIngestRelayOpenEventsStoresRows(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.GetDB().AutoMigrate(&model.Agent{}, &model.RelayNode{}, &model.RelayOpenEvent{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-relay-audit", ProjectID: 0, Hostname: "n1", IP: "10.0.0.1",
		Status: model.AgentStatusAllowed, AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := db.GetDB().Create(agent).Error; err != nil {
		t.Fatalf("create agent: %v", err)
	}
	node := &model.RelayNode{ProjectID: 7, AgentID: agent.ID, Name: "relay-a", NodeID: "/a", Enabled: true}
	if err := db.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create relay node: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Relay: conf.RelayConfig{AuditEnabled: true}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ev := map[string]any{"trace_id": "trace-1", "node_id": "", "origin": "/a", "target": "/a/b",
		"service": "http", "result": "ok", "duration_ms": 15, "bytes": 128, "observed_at": "2026-12-16T00:00:00Z"}
	raw, _ := json.Marshal([]map[string]any{ev})
	payload := buildPluginData("relay", DataTypeRelayOpenEvent, raw)
	n, err := NewService().Ingest(context.Background(), agent.ID, payload)
	if err != nil || n != 1 {
		t.Fatalf("ingest n=%d err=%v", n, err)
	}
	rows, total, err := dao.NewRelayOpenEventRepository().List(context.Background(), dao.RelayOpenEventFilter{ProjectID: 7})
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("list total=%d rows=%d err=%v", total, len(rows), err)
	}
	row := rows[0]
	if row.ProjectID != 7 || row.NodeID != "/a" || row.TraceID != "trace-1" || row.Result != "ok" || row.Bytes != 128 {
		t.Fatalf("stored row = %+v", row)
	}
	conf.GlobalConfig.Relay.AuditEnabled = false
	if n, err := NewService().Ingest(context.Background(), agent.ID, payload); err != nil || n != 0 {
		t.Fatalf("disabled ingest n=%d err=%v", n, err)
	}
	_, total, _ = dao.NewRelayOpenEventRepository().List(context.Background(), dao.RelayOpenEventFilter{ProjectID: 7})
	if total != 1 {
		t.Fatalf("disabled audit wrote rows: total=%d", total)
	}
}
