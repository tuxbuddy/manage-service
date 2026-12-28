package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Test-only receipt book. Only the existing project, external alert and audit
// services touch the in-memory SQLite database. No event API or registered type.
var writeC06Projection = flag.Bool("c06.projection", false, "regenerate reviewed C06 browser data")

type reviewEvent struct {
	Schema   string `json:"schema"`
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Observed string `json:"observed_at"`
	Engine   string `json:"engine"`
	Resource string `json:"resource_id,omitempty"`
}
type delivery46 struct {
	ID       string      `json:"event_id"`
	Node     string      `json:"node"`
	Received string      `json:"received_at"`
	Event    reviewEvent `json:"event"`
}
type accepted46 struct {
	delivery46
	Tier                  string `json:"tier"`
	AlertRef              string `json:"alert_ref,omitempty"`
	ExternalSeverity      string `json:"external_severity,omitempty"`
	project, agent, alert uint64
}
type fixtureNode struct {
	Project, Tier, Engine, Reason string
}
type review46 struct {
	enabled, alerts bool
	service         *Service
	nodes           map[string]fixtureNode
	agents          map[string]*model.Agent
	entries         map[string]accepted46
	auditCount      int
}

func (b *review46) record(ctx context.Context, uid uint64, action, result, id string, status int) {
	b.auditCount++
	b.service.audit.Record(ctx, auditsvc.Entry{
		UserID: uid, Action: action, ModuleID: "c06-review", ResourceType: "fixture",
		ResourceID: id, Status: status, Detail: result, RequestID: fmt.Sprintf("sample-%03d", b.auditCount),
	})
}

func (b *review46) receive(ctx context.Context, d delivery46) (result string, err error) {
	defer func() {
		id, status := "", 400
		if result == "accepted" || result == "duplicate" {
			id, status = d.ID, 200
		}
		b.record(ctx, 0, model.AuditActionWrite, result, id, status)
	}()
	if !b.enabled {
		return "disabled", nil
	}
	node, ok := b.nodes[d.Node]
	agent := b.agents[d.Node]
	e := d.Event
	at, atErr := time.Parse(time.RFC3339, e.Observed)
	received, receiptErr := time.Parse(time.RFC3339, d.Received)
	if !ok || agent == nil || node.Tier == "C" || e.Engine != node.Engine ||
		(e.Resource != "" && e.Resource != d.Node) {
		return "ownership", nil
	}
	current, err := dao.NewAgentRepository().GetByID(ctx, agent.ID)
	if err != nil || current.ProjectID != agent.ProjectID || current.AgentUUID != agent.AgentUUID {
		return "ownership", nil
	}
	if e.Schema != "security-event/v1" || d.ID == "" || strings.TrimSpace(e.Kind) == "" {
		return "format", nil
	}
	if atErr != nil || receiptErr != nil || at.After(received) {
		return "time", nil
	}
	if !slices.Contains([]string{"info", "low", "medium", "high", "critical"}, e.Severity) {
		return "severity", nil
	}
	if old, exists := b.entries[d.ID]; exists {
		if d.Node != old.Node || e != old.Event || agent.ProjectID != old.project {
			return "conflict", nil
		}
		return "duplicate", nil
	}
	row := accepted46{delivery46: d, Tier: node.Tier, agent: agent.ID, project: agent.ProjectID}
	if b.alerts && (e.Severity == "high" || e.Severity == "critical") {
		row.AlertRef = "sample-" + d.ID
		in := InboundAlert{
			Fingerprint: row.AlertRef, Status: "firing", StartsAt: at, Source: "c06-review",
			Labels: map[string]string{
				"project_id": itoa(row.project), "agent_id": itoa(row.agent),
				"alertname": e.Kind, "severity": e.Severity, "event_id": d.ID,
			},
			Annotations: map[string]string{"summary": "C06 sample"},
		}
		res, ingestErr := b.service.IngestExternal(ctx, []InboundAlert{in})
		if ingestErr != nil || res.Created != 1 || len(res.Results) != 1 {
			return "failed", fmt.Errorf("expected one alert for %s: %+v %v", d.ID, res, ingestErr)
		}
		row.alert = res.Results[0].AlertID
		row.ExternalSeverity = externalSeverity(in.Labels)
	}
	b.entries[d.ID] = row
	return "accepted", nil
}

func (b *review46) get(ctx context.Context, user *model.User, id string) (accepted46, bool) {
	reject := func() (accepted46, bool) {
		b.record(ctx, user.ID, model.AuditActionRead, "unavailable", "", 403)
		return accepted46{}, false
	}
	row, exists := b.entries[id]
	if !b.enabled || !exists {
		return reject()
	}
	if _, err := b.service.projects.Get(ctx, user, row.project); err != nil {
		return reject()
	}
	active, err := dao.NewAgentRepository().GetByID(ctx, row.agent)
	if err != nil || active.ProjectID != row.project || active.AgentUUID != b.agents[row.Node].AgentUUID {
		return reject()
	}
	if row.alert != 0 {
		alert, err := b.service.GetAlert(ctx, user, row.alert)
		if err != nil || alert.Fingerprint != row.AlertRef || alert.ProjectID != row.project ||
			alert.AgentID != row.agent || alert.Severity != row.ExternalSeverity {
			return reject()
		}
	}
	b.record(ctx, user.ID, model.AuditActionRead, "visible", id, 200)
	return row, true
}

func TestC06Review(t *testing.T) {
	for _, tc := range []struct {
		name            string
		enabled, alerts bool
		want            int
	}{
		{"off", false, false, 0}, {"alerts-alone", false, true, 0}, {"ledger-only", true, false, 0}, {"both", true, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkBatch46(t, tc.enabled, tc.alerts, tc.want)
		})
	}
}

func checkBatch46(t *testing.T, enabled, alerts bool, wantAlerts int) {
	t.Helper()
	ctx := t.Context()
	service, _, _, admin, project, first, _ := setup(t)
	other := &model.Project{Name: "other", OwnerID: admin.ID}
	projects := dao.NewProjectRepository()
	if err := projects.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	reader := &model.User{ID: 710, Username: "reader", Status: model.UserStatusActive}
	if err := projects.AddMember(ctx, &model.ProjectMember{UserID: reader.ID, ProjectID: project.ID, Role: model.ProjectRoleMember}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../testdata/c06/samples.json")
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Nodes      map[string]fixtureNode
		Deliveries []delivery46
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	b := review46{enabled: enabled, alerts: alerts, service: service, nodes: input.Nodes,
		agents: map[string]*model.Agent{"node-a": first}, entries: map[string]accepted46{}}
	for name, node := range b.nodes {
		if name == "node-a" {
			continue
		}
		pid := project.ID
		if node.Project == "other" {
			pid = other.ID
		}
		agent := &model.Agent{AgentUUID: "test-" + name, Hostname: name, ProjectID: pid, Status: model.AgentStatusAllowed}
		if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
			t.Fatal(err)
		}
		b.agents[name] = agent
	}
	expected := []string{"accepted", "accepted", "accepted", "duplicate", "accepted", "accepted",
		"duplicate", "severity", "time", "format", "ownership", "conflict"}
	if len(input.Deliveries) != len(expected) {
		t.Fatal("batch size")
	}
	for pass := 0; pass < 2; pass++ {
		for i, d := range input.Deliveries {
			want := expected[i]
			if pass == 1 && want == "accepted" {
				want = "duplicate"
			}
			if !enabled {
				want = "disabled"
			}
			got, err := b.receive(ctx, d)
			if err != nil || got != want {
				t.Fatalf("pass=%d row=%d: %s want %s: %v", pass, i, got, want, err)
			}
		}
	}
	var alertCount int64
	if err := db.GetDB().Model(&model.AlertInstance{}).Count(&alertCount).Error; err != nil || alertCount != int64(wantAlerts) {
		t.Fatalf("alerts=%d: %v", alertCount, err)
	}
	if !enabled {
		if len(b.entries) != 0 {
			t.Fatal("disabled ledger changed")
		}
		if row, ok := b.get(ctx, reader, "S101"); ok || row != (accepted46{}) {
			t.Fatal("disabled disclosure")
		}
	} else {
		checkScope46(t, &b, reader, admin, project.ID, other.ID)
	}
	var log []model.AuditLog
	if err := db.GetDB().Where("module_id = ?", "c06-review").Order("id").Find(&log).Error; err != nil || len(log) != b.auditCount {
		t.Fatalf("audit: %d/%d: %v", len(log), b.auditCount, err)
	}
	denied := 0
	for i, r := range log {
		if r.Status == 403 {
			denied++
			if r.UserID != reader.ID || r.Detail != "unavailable" {
				t.Fatal("inconsistent denial audit")
			}
		}
		if r.RequestID != fmt.Sprintf("sample-%03d", i+1) || r.Detail == "" || strings.Contains(r.Detail, "node-") ||
			(r.Status >= 400 && r.ResourceID != "") {
			t.Fatalf("unexpected audit at %d", i)
		}
	}
	if (enabled && denied != 5) || (!enabled && denied != 1) {
		t.Fatalf("missing read denials: %d", denied)
	}
	t.Logf("after full retry: entries=%d alerts=%d review audits=%d", len(b.entries), alertCount, len(log))
}

func checkScope46(t *testing.T, b *review46, reader, admin *model.User, project, other uint64) {
	t.Helper()
	ctx := t.Context()
	if len(b.entries) != 5 {
		t.Fatal("entry count")
	}
	var rows []accepted46
	for id := range b.entries {
		if row, ok := b.get(ctx, reader, id); ok {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b accepted46) int {
		return strings.Compare(b.Event.Observed, a.Event.Observed)
	})
	if len(rows) != 4 {
		t.Fatalf("unexpected visible count: %d", len(rows))
	}
	for i, id := range []string{"S103", "S102", "S101", "S104"} {
		row := rows[i]
		if row.ID != id {
			t.Fatalf("access missing for %s", id)
		}
		if b.alerts && (row.AlertRef != "") != (id == "S101" || id == "S104") {
			t.Fatal("wrong alert link")
		}
	}
	if _, ok := b.get(ctx, admin, "S105"); !ok {
		t.Fatal("other project was not ingested")
	}
	if b.alerts {
		if rows[2].ExternalSeverity != "warning" || rows[3].ExternalSeverity != "critical" {
			t.Fatal("recheck external severity mapping")
		}
		if _, err := b.service.GetAlert(ctx, reader, b.entries["S105"].alert); err == nil {
			t.Fatal("foreign alert returned")
		}
		degraded := b.agents["node-d"]
		if _, err := b.service.projects.Get(ctx, reader, degraded.ProjectID); err != nil ||
			degraded.ProjectID != project || b.nodes["node-d"].Tier != "C" {
			t.Fatal("unavailable capability report")
		}
		checkProjection46(t, rows, b.nodes["node-d"].Reason)
	}
	deny := func(id string) {
		t.Helper()
		if out, ok := b.get(ctx, reader, id); ok || out != (accepted46{}) {
			t.Fatalf("disclosed %s", id)
		}
	}
	deny("S105")
	deny("absent")
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", b.agents["node-a"].ID).Update("project_id", other).Error; err != nil {
		t.Fatal(err)
	}
	deny("S101")
	if n, err := dao.NewProjectRepository().RemoveMember(ctx, project, reader.ID); err != nil || n != 1 {
		t.Fatal("failed removal")
	}
	deny("S103")
}

func checkProjection46(t *testing.T, rows []accepted46, reason string) {
	t.Helper()
	for i := 1; i < len(rows); i++ {
		if rows[i-1].Event.Observed <= rows[i].Event.Observed {
			t.Fatal("wrong event order")
		}
	}
	data, err := json.MarshalIndent(map[string]any{"rows": rows, "degraded": map[string]string{"node": "node-d", "tier": "C", "reason": reason}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	const path = "../testdata/c06/visible.json"
	if *writeC06Projection {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, expected) {
		t.Fatal("review projection drift")
	}
}
