package plugindata

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func planEnvelope(name, version string, typ uint64, payloads ...string) []byte {
	out := appendStringField(nil, 1, name)
	out = appendStringField(out, 2, version)
	out = appendVarintField(out, 10, typ)
	for _, p := range payloads {
		out = appendBytesField(out, 11, []byte(p))
	}
	return out
}

func TestEdgePlanEnvelope(t *testing.T) {
	const name = "edge-local-plan:host"
	const valid = `{"plan":"host","kind":"collect_metric","ts":1736044222,"ok":true,"output":"untrusted host output"}`
	snap := strings.Replace(valid, "collect_metric", "diag_snapshot", 1)
	for _, c := range []struct {
		typ uint64
		raw string
	}{{1, valid}, {3, snap}, {3, strings.Replace(snap, `"ok":true`, `"ok":false,"error":"timeout"`, 1)}} {
		wire := planEnvelope(name, "1", c.typ, c.raw)
		for _, raw := range [][]byte{wire, zlibRaw(t, wire)} {
			p, err := DecodeTyped(raw)
			if err != nil || p == nil || p.EdgePlan == nil || p.EdgePlan.ObservedAt.Unix() != 1736044222 || p.EdgePlan.Plan != "host" {
				t.Fatalf("decode type %d: %+v %v", c.typ, p, err)
			}
		}
	}
	for _, raw := range [][]byte{
		planEnvelope("another", "1", 3, snap),
		planEnvelope("edge-local-plan:other", "1", 1, valid),
		planEnvelope(name, "2", 1, valid),
		planEnvelope(name, "1", 3, valid),
		planEnvelope(name, "1", 1, snap),
		planEnvelope(name, "1", 0, valid),
		planEnvelope(name, "1", 1),
		planEnvelope(name, "1", 1, valid, valid),
		planEnvelope(name, "1", 1, valid+valid),
		planEnvelope(name, "1", 1, strings.Replace(valid, "1736044222", "0", 1)),
		planEnvelope(name, "1", 1, strings.Replace(valid, "1736044222", "5099999999", 1)),
		planEnvelope(name, "1", 1, strings.Replace(valid, `"ok"`, `"extra"`, 1)),
		planEnvelope(name, "1", 1, strings.Replace(valid, `"ok":true,`, "", 1)),
		planEnvelope(name, "1", 1, strings.Replace(valid, "untrusted host output", strings.Repeat("x", 65537), 1)),
	} {
		if _, err := DecodeTyped(raw); err == nil {
			t.Fatalf("unexpectedly accepted invalid plan length %d", len(raw))
		}
	}
	if out, err := DecodeTyped(planEnvelope("os_monitor", "1", 1, valid)); err != nil || out != nil {
		t.Fatalf("legacy metrics dispatch changed: %+v %v", out, err)
	}
}

func TestEdgePlanReplayAndRetention(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	g := db.GetDB()
	if err := g.AutoMigrate(&model.Agent{}, &model.EdgePlanRun{}); err != nil {
		t.Fatal(err)
	}
	a := &model.Agent{AgentUUID: "edge-1", Hostname: "test", Status: model.AgentStatusAllowed, AgentInstalled: true, ProjectID: 11}
	if err := g.Create(a).Error; err != nil {
		t.Fatal(err)
	}
	s := NewService()
	ctx := t.Context()
	wire := zlibRaw(t, planEnvelope("edge-local-plan:host", "1", 3, `{"plan":"host","kind":"diag_snapshot","ts":1736044222,"ok":true,"output":"PRIVATE","truncated":true}`))
	for range 3 {
		if n, err := s.Ingest(ctx, a.ID, wire); err != nil || n != 1 {
			t.Fatalf("ack %d, %v", n, err)
		}
	}
	var runs []model.EdgePlanRun
	if err := g.Find(&runs).Error; err != nil || len(runs) != 1 || !strings.Contains(string(runs[0].Payload), "PRIVATE") {
		t.Fatalf("replay rows=%d err=%v", len(runs), err)
	}
	r := runs[0]
	if r.ObservedAt.Unix() != 1736044222 || r.ReceivedAt.Before(time.Now().Add(-time.Hour)) || !r.Truncated {
		t.Fatalf("time/truncation lost: %+v", r)
	}
	start := r.ObservedAt.Add(-time.Minute)
	for _, tc := range []struct {
		project, agent uint64
		uuid           string
		from           time.Time
		want           int
	}{
		{11, a.ID, "edge-1", start, 1},
		{12, a.ID, "edge-1", start, 0},
		{11, a.ID + 1, "edge-1", start, 0},
		{11, a.ID, "Edge-1", start, 0},
		{11, a.ID, "edge-1", r.ObservedAt.Add(time.Second), 0},
	} {
		rows, err := s.rows.EdgePlans(ctx, tc.project, tc.agent, tc.uuid, tc.from, time.Now())
		if err != nil || len(rows) != tc.want {
			t.Fatalf("scope=%+v count=%d err=%v", tc, len(rows), err)
		}
		for _, row := range rows {
			b, _ := json.Marshal(row)
			if len(row.Payload) != 0 || strings.Contains(string(b), "PRIVATE") || row.ReplayKey != "" {
				t.Fatal("raw plan leaked")
			}
		}
	}
	if n, err := s.rows.DeleteEdgePlansBefore(ctx, r.ObservedAt.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("premature deletion: %d %v", n, err)
	}
	if n, err := s.rows.DeleteEdgePlansBefore(ctx, r.ReceivedAt.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("expires from receipt: %d %v", n, err)
	}
	if err := g.Model(a).Update("agent_installed", false).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ingest(ctx, a.ID, wire); err == nil {
		t.Fatal("uninstalled agent accepted")
	}
}
