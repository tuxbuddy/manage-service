package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func dutyAlert(t *testing.T, s *Service, n *model.Agent, kind string) *model.AlertInstance {
	t.Helper()
	a := &model.AlertInstance{Source: model.AlertSourceMetric, RuleID: 88, RuleName: "检查 " + kind, Kind: kind, AgentID: n.ID, ProjectID: n.ProjectID, ResourceID: n.AgentUUID, FiredAt: s.now(), CreatedAt: s.now(), Summary: "private notes", Severity: "warning", State: "firing", EvidenceJSON: `{"original":true}`}
	if err := s.openDuty(t.Context(), a, n, nil); err != nil {
		t.Fatal(err)
	}
	return a
}
func dutyUser(t *testing.T, p uint64, name string) *model.User {
	t.Helper()
	u := &model.User{Username: name, PasswordHash: "x", DisplayName: name, Status: model.UserStatusActive}
	if err := db.GetDB().Create(u).Error; err != nil {
		t.Fatal(err)
	}
	if p != 0 {
		if err := db.GetDB().Create(&model.ProjectMember{UserID: u.ID, ProjectID: p, Role: model.ProjectRoleMember}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return u
}
func noDutyError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func mustBeDenied(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected request to be refused")
	}
}

func TestDutyHandoffAndAssociation(t *testing.T) {
	s, _, _, admin, p, n, clock := setup(t)
	ctx := t.Context()
	op := dutyUser(t, p.ID, "operator")
	peer := dutyUser(t, p.ID, "peer")
	outsider := dutyUser(t, 0, "outsider")
	a := dutyAlert(t, s, n, "container_cpu_throttled")
	b := dutyAlert(t, s, n, "disk_util")
	different := *n
	different.AgentUUID = "unrelated-resource"
	dutyAlert(t, s, &different, "other")
	foreign := *n
	foreign.ProjectID++
	bad := dutyAlert(t, s, &foreign, "other-project")
	(*clock)(s.now().Add(11 * time.Minute))
	dutyAlert(t, s, n, "late")
	v, err := s.GetIncident(ctx, op, p.ID, a.IncidentID, a.ID, 0)
	noDutyError(t, err)
	if len(v.Candidates) != 1 || v.Candidates[0].ID != b.ID || len(v.Alerts) != 1 || v.CanManage || len(v.Events) != 1 {
		t.Fatalf("candidate grouping %+v", v)
	}
	_, err = s.GetIncident(ctx, outsider, p.ID, a.IncidentID, 0, 0)
	mustBeDenied(t, err)
	_, err = s.GetIncident(ctx, op, p.ID, bad.IncidentID, 0, 0)
	mustBeDenied(t, err)
	_, err = s.SetDuty(ctx, op, p.ID, model.DutyPolicy{DefaultGroup: "all"})
	mustBeDenied(t, err)
	_, err = s.Duty(ctx, outsider, p.ID)
	mustBeDenied(t, err)
	_, err = s.Deliveries(ctx, outsider, p.ID, 0, 0, 0)
	mustBeDenied(t, err)
	_, err = s.Act(ctx, op, p.ID, a.IncidentID, DutyAction{Action: "close", Version: 1, Note: "no"})
	mustBeDenied(t, err)
	claim := DutyAction{Action: "claim", Version: 1}
	i, err := s.Act(ctx, op, p.ID, a.IncidentID, claim)
	noDutyError(t, err)
	if i.OwnerID != op.ID || i.Version != 2 || i.ClaimBy != nil {
		t.Fatalf("claim: %+v", i)
	}
	_, err = s.Act(ctx, peer, p.ID, a.IncidentID, claim)
	mustBeDenied(t, err)
	_, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "assign", Version: i.Version, OwnerID: outsider.ID})
	mustBeDenied(t, err)
	_, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "transfer", Version: i.Version, GroupName: "unknown"})
	mustBeDenied(t, err)
	_, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "merge", Version: i.Version, RelatedID: bad.IncidentID, RelatedVersion: 1, Note: "bad"})
	mustBeDenied(t, err)
	_, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "merge", Version: i.Version, RelatedID: b.IncidentID, RelatedVersion: 3, Note: "stale"})
	mustBeDenied(t, err)
	i, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "merge", Version: i.Version, RelatedID: b.IncidentID, RelatedVersion: 1, Note: "同一变更"})
	noDutyError(t, err)
	merged, err := s.GetIncident(ctx, peer, p.ID, b.IncidentID, 0, 0)
	noDutyError(t, err)
	if merged.Incident.MergedInto != i.ID || len(merged.Events) != 2 || merged.Events[0].RelatedID != i.ID {
		t.Fatalf("lost shared link %+v", merged)
	}
	v, err = s.GetIncident(ctx, peer, p.ID, i.ID, 0, 0)
	noDutyError(t, err)
	if len(v.Alerts) != 2 || v.Alerts[0].EvidenceJSON != "" {
		t.Fatalf("bad members %+v", v.Alerts)
	}
	split, err := s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "split", Version: i.Version, AlertID: b.ID, Note: "无共同诱因"})
	noDutyError(t, err)
	raw, err := s.GetAlert(ctx, peer, b.ID)
	noDutyError(t, err)
	if split.ID == i.ID || split.ID != raw.IncidentID || raw.EvidenceJSON != b.EvidenceJSON || raw.State != "firing" {
		t.Fatalf("lost original %+v", raw)
	}
	_, err = s.Act(ctx, admin, p.ID, split.ID, DutyAction{Action: "split", Version: split.Version, AlertID: b.ID, Note: "only one"})
	mustBeDenied(t, err)
	fresh, err := s.GetIncident(ctx, op, p.ID, i.ID, 0, 0)
	noDutyError(t, err)
	i, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "handoff", Version: fresh.Incident.Version, Impact: "仅订单容器", NextStep: "核对请求量"})
	noDutyError(t, err)
	i, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "assign", Version: i.Version, OwnerID: peer.ID})
	noDutyError(t, err)
	_, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "close", Version: i.Version, Note: "not owner"})
	mustBeDenied(t, err)
	mine, total, err := s.ListIncidents(ctx, peer, p.ID, "mine", 1, 20)
	noDutyError(t, err)
	if total != 1 || mine[0].Impact != "仅订单容器" {
		t.Fatalf("missing handoff %+v", mine)
	}
	i, err = s.Act(ctx, peer, p.ID, i.ID, DutyAction{Action: "close", Version: i.Version, Note: "完成"})
	noDutyError(t, err)
	raw, err = s.GetAlert(ctx, peer, a.ID)
	noDutyError(t, err)
	if raw.State != "firing" || i.Status != "closed" {
		t.Fatal("case closure changed signal")
	}
	i, err = s.Act(ctx, peer, p.ID, i.ID, DutyAction{Action: "reopen", Version: i.Version, Note: "再次出现"})
	noDutyError(t, err)
	for j := 0; j < 52; j++ {
		i, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: "note", Version: i.Version, Note: fmt.Sprint(j)})
		noDutyError(t, err)
	}
	v, err = s.GetIncident(ctx, op, p.ID, i.ID, 0, 0)
	noDutyError(t, err)
	if !v.More || len(v.Events) != 50 || v.Events[0].Note != "51" {
		t.Fatal("missing timeline cursor")
	}
	older, err := s.GetIncident(ctx, peer, p.ID, i.ID, 0, v.Events[49].ID)
	noDutyError(t, err)
	if older.More || len(older.Events) != 10 || older.Events[9].Action != "opened" || older.Events[0].ID >= v.Events[49].ID {
		t.Fatalf("timeline gap %+v", older.Events)
	}
}

type dutyReceiver struct {
	mu       sync.Mutex
	url      string
	messages map[string][]map[string]any
}

func newDutyReceiver(t *testing.T) *dutyReceiver {
	t.Helper()
	d := &dutyReceiver{messages: map[string][]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			w.WriteHeader(400)
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/")
		d.messages[key] = append(d.messages[key], m)
		if key == "bad" || key == "retry" && len(d.messages[key]) == 1 {
			w.WriteHeader(503)
			_, _ = w.Write([]byte("private webhook error"))
			return
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(srv.Close)
	d.url = srv.URL
	return d
}
func (d *dutyReceiver) hook(t *testing.T, s *Service, u *model.User, scope model.ChannelScope, name string) *ChannelView {
	t.Helper()
	ch, err := s.CreateChannel(t.Context(), u, ChannelInput{ChannelScope: scope, Name: name, Type: ChannelTypeWebhook, Config: mustJSON(t, ChannelConfig{URL: d.url + "/" + name})})
	noDutyError(t, err)
	return ch
}
func (d *dutyReceiver) got(name string) []map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]map[string]any(nil), d.messages[name]...)
}
func TestDutyRoutingIsolationSilenceAndEscalation(t *testing.T) {
	t.Setenv("ALERT_CONSOLE_ORIGIN", "https://ops.example.test")
	s, _, _, admin, p, n, clock := setup(t)
	s.notify = nil
	ctx := t.Context()
	other := model.Project{Name: "other", OwnerID: admin.ID}
	noDutyError(t, db.GetDB().Create(&other).Error)
	sink := newDutyReceiver(t)
	for _, x := range []struct {
		project               uint64
		group, env, min, name string
	}{
		{p.ID, "orders", "prod", "warning", "owner"},
		{p.ID, "orders", "dev", "", "dev"},
		{p.ID, "orders", "", "critical", "critical"},
		{p.ID, "", "", "", "fallback"},
		{p.ID, "secondary", "", "", "esc"},
		{other.ID, "orders", "prod", "", "foreign"},
		{0, "", "", "", "legacy"},
	} {
		sink.hook(t, s, admin, model.ChannelScope{ProjectID: x.project, GroupName: x.group, Environment: x.env, MinSeverity: x.min}, x.name)
	}
	pol := model.DutyPolicy{DefaultGroup: "primary", ClaimTimeoutSec: 45, EscalationGroup: "secondary"}
	policy, err := s.SetDuty(ctx, admin, p.ID, pol)
	noDutyError(t, err)
	_, err = s.SetDuty(ctx, admin, p.ID, pol)
	mustBeDenied(t, err)
	if policy.Version != 1 {
		t.Fatal("policy lost version")
	}
	s.assets = func(context.Context, *model.Agent) agentsvc.AssetContext {
		return agentsvc.AssetContext{State: "linked", Environment: "prod", HostOwners: []string{"orders"}}
	}
	a := dutyAlert(t, s, n, "cpu_usage")
	s.notifyAlert(ctx, a)
	s.notifyAlert(ctx, a)
	v, err := s.GetIncident(ctx, admin, p.ID, a.IncidentID, a.ID, 0)
	noDutyError(t, err)
	if v.Incident.AssignmentSource != "ark" || v.Incident.GroupName != "orders" || v.Incident.ClaimBy == nil || len(sink.got("owner")) != 1 {
		t.Fatalf("ark routing failed %+v", v.Incident)
	}
	if !strings.HasPrefix(fmt.Sprint(sink.got("owner")[0]["link"]), "https://ops.example.test/#/manage/alerts?") {
		t.Fatal("missing deep link")
	}
	(*clock)(s.now().Add(45 * time.Second))
	noDutyError(t, s.EscalateDue(ctx))
	noDutyError(t, s.EscalateDue(ctx))
	v, err = s.GetIncident(ctx, admin, p.ID, a.IncidentID, a.ID, 0)
	noDutyError(t, err)
	if v.Incident.AssignmentSource != "timeout" || v.Incident.GroupName != "secondary" || v.Incident.ClaimBy != nil || len(sink.got("esc")) != 1 {
		t.Fatalf("transfer failed %+v", v.Incident)
	}
	for _, name := range []string{"dev", "critical", "legacy", "foreign", "fallback"} {
		if len(sink.got(name)) != 0 {
			t.Fatalf("misrouted to %s", name)
		}
	}
	s.assets = func(context.Context, *model.Agent) agentsvc.AssetContext {
		return agentsvc.AssetContext{State: "stale", Environment: "prod", HostOwners: []string{"orders"}}
	}
	m := model.AlertSilence{AgentID: n.ID, GroupName: "primary", Kind: "cpu_usage", Reason: "发布", StartsAt: s.now(), EndsAt: s.now().Add(time.Minute)}
	mute, err := s.Mute(ctx, admin, p.ID, m, false)
	noDutyError(t, err)
	b := dutyAlert(t, s, n, "cpu_usage")
	s.notifyAlert(ctx, b)
	receipts, err := s.Deliveries(ctx, admin, p.ID, b.IncidentID, 0, 0)
	noDutyError(t, err)
	if len(receipts) != 1 || receipts[0].SilenceID != mute.ID || receipts[0].Status != "silenced" || len(sink.got("fallback")) != 0 {
		t.Fatalf("maintenance %+v", receipts)
	}
	_, err = s.Act(ctx, admin, p.ID, b.IncidentID, DutyAction{Action: "claim", Version: 1})
	noDutyError(t, err)
	c := dutyAlert(t, s, n, "not_muted")
	s.notifyAlert(ctx, c)
	if len(sink.got("fallback")) != 1 || c.Environment != "" {
		t.Fatal("unavailable Ark did not use project route")
	}
	(*clock)(s.now().Add(time.Minute))
	f := dutyAlert(t, s, n, "cpu_usage")
	s.notifyAlert(ctx, f)
	if len(sink.got("fallback")) != 2 {
		t.Fatal("silence was not half-open")
	}
	noDutyError(t, s.EscalateDue(ctx))
	if len(sink.got("esc")) != 2 {
		t.Fatal("claimed alert was escalated or unclaimed alert missed")
	}
	_, err = s.Mute(ctx, admin, other.ID, m, false)
	mustBeDenied(t, err)
	noDutyError(t, s.Unmute(ctx, admin, p.ID, mustNewMute(t, s, admin, p.ID)))
}
func mustNewMute(t *testing.T, s *Service, u *model.User, p uint64) uint64 {
	t.Helper()
	mute, err := s.Mute(t.Context(), u, p, model.AlertSilence{StartsAt: s.now(), EndsAt: s.now().Add(time.Hour), Reason: "全项目维护"}, true)
	noDutyError(t, err)
	return mute.ID
}

func TestDutyRecoveryLeasesSupersededAndRetry(t *testing.T) {
	t.Setenv("ALERT_NOTIFY_RETRY", "true")
	s, _, _, admin, p, n, advance := setup(t)
	s.notify = nil
	ctx := t.Context()
	sink := newDutyReceiver(t)
	scope := model.ChannelScope{ProjectID: p.ID}
	sink.hook(t, s, admin, scope, "retry")
	sink.hook(t, s, admin, scope, "ok")
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID, GroupName: "backup"}, "backup")
	a := dutyAlert(t, s, n, "a")
	// No call to notifyAlert. The original process died after opening.
	(*advance)(s.now().Add(31 * time.Second))
	successor := NewService()
	successor.now = s.now
	noDutyError(t, successor.recoverRoutes(ctx))
	noDutyError(t, successor.recoverRoutes(ctx))
	receipts, err := s.Deliveries(ctx, admin, p.ID, 0, a.ID, 0)
	noDutyError(t, err)
	if len(receipts) != 2 || len(sink.got("ok")) != 1 || len(sink.got("retry")) != 1 {
		t.Fatalf("lost/duplicate page: %+v", receipts)
	}
	data := string(mustJSON(t, receipts))
	if strings.Contains(data, sink.url) || strings.Contains(data, "private") || !strings.Contains(data, "channel_error") {
		t.Fatal(data)
	}
	(*advance)(s.now().Add(5 * time.Second))
	noDutyError(t, s.processDeliveries(ctx, nil))
	if len(sink.got("ok")) != 1 || len(sink.got("retry")) != 2 || sink.got("retry")[0]["delivery_id"] != sink.got("retry")[1]["delivery_id"] {
		t.Fatal("retry duplicated a successful delivery or lost idempotency key")
	}
	b := dutyAlert(t, s, n, "b")
	set, err := s.routes(ctx, p.ID, s.now())
	noDutyError(t, err)
	staged, err := s.plans(ctx, b, nil, set, s.now())
	noDutyError(t, err)
	noDutyError(t, s.rules.StageDeliveries(ctx, staged, nil))
	due, err := s.rules.DueDeliveries(ctx, s.now(), []uint64{b.ID}, 10)
	noDutyError(t, err)
	if len(due) != 2 {
		t.Fatal("missing pending deliveries")
	}
	old := due[0]
	locked, err := s.rules.ClaimDelivery(ctx, &old, s.now())
	noDutyError(t, err)
	if !locked {
		t.Fatal("lease failed")
	}
	locked, err = s.rules.ClaimDelivery(ctx, &due[0], s.now())
	noDutyError(t, err)
	if locked {
		t.Fatal("two leaders got same lease")
	}
	_, err = s.Act(ctx, admin, p.ID, b.IncidentID, DutyAction{Action: "transfer", Version: 1, GroupName: "backup"})
	noDutyError(t, err)
	(*advance)(s.now().Add(121 * time.Second))
	noDutyError(t, successor.processDeliveries(ctx, nil))
	noDutyError(t, s.finishDelivery(ctx, &old, "sent", ""))
	receipts, err = s.Deliveries(ctx, admin, p.ID, 0, b.ID, 0)
	noDutyError(t, err)
	if len(sink.got("ok")) != 1 || len(sink.got("retry")) != 2 || len(sink.got("backup")) != 1 || len(receipts) != 3 {
		t.Fatalf("old destination called %+v", receipts)
	}
	for _, r := range receipts {
		if r.Event == "firing" && r.Reason != "route_changed" {
			t.Fatalf("late result changed a receipt: %+v", r)
		}
	}
	c := dutyAlert(t, s, n, "c")
	staged, err = s.plans(ctx, c, nil, set, s.now())
	noDutyError(t, err)
	noDutyError(t, s.rules.StageDeliveries(ctx, staged, nil))
	mark := mustNewMute(t, s, admin, p.ID)
	noDutyError(t, s.processDeliveries(ctx, nil))
	receipts, err = s.Deliveries(ctx, admin, p.ID, 0, c.ID, 0)
	noDutyError(t, err)
	if len(receipts) != 2 || receipts[0].SilenceID != mark || receipts[1].Status != "silenced" {
		t.Fatalf("late silence was ignored %+v", receipts)
	}
	noDutyError(t, s.Unmute(ctx, admin, p.ID, mark))
	d := dutyAlert(t, s, n, "d")
	_, err = s.AckAlert(ctx, admin, d.ID)
	noDutyError(t, err)
	_, err = s.AckAlert(ctx, admin, d.ID)
	noDutyError(t, err)
	_, err = s.CloseAlert(ctx, admin, d.ID, "人工判断")
	noDutyError(t, err)
	(*advance)(s.now().Add(time.Minute))
	noDutyError(t, s.recoverRoutes(ctx))
	v, err := s.GetIncident(ctx, admin, p.ID, d.IncidentID, 0, 0)
	noDutyError(t, err)
	if len(v.Events) != 3 || v.Events[0].Action != "closed" || v.Events[0].Note != "人工判断" || v.Events[1].ActorID != admin.ID || v.Incident.Status != "open" {
		t.Fatalf("wrong timeline %+v", v)
	}
	if len(sink.got("ok")) != 2 || sink.got("ok")[1]["event"] != "closed" {
		t.Fatal("a late firing overwrote manual closure")
	}
	routes, err := s.rules.DueRoutes(ctx, s.now(), 0)
	noDutyError(t, err)
	if len(routes) != 0 {
		t.Fatal("orphaned route")
	}
}

func TestDutyExternalSyncAndAggregation(t *testing.T) {
	s, _, _, admin, p, n, _ := setup(t)
	ctx := t.Context()
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID}, "local")
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID, StatusOnly: true}, "status")
	_, err := s.SetDuty(ctx, admin, p.ID, model.DutyPolicy{DefaultGroup: "manage", ExternalOnly: true, ClaimTimeoutSec: 30, EscalationGroup: "test"})
	mustBeDenied(t, err)
	pol, err := s.SetDuty(ctx, admin, p.ID, model.DutyPolicy{DefaultGroup: "manage", ExternalOnly: true})
	noDutyError(t, err)
	a := dutyAlert(t, s, n, "a")
	a.Fingerprint = "upstream-123"
	noDutyError(t, s.rules.UpdateInstance(ctx, a.ID, map[string]any{"fingerprint": a.Fingerprint}))
	s.notify = nil
	s.notifyAlert(ctx, a)
	_, err = s.Act(ctx, admin, p.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
	noDutyError(t, err)
	if len(sink.got("local")) != 0 || len(sink.got("status")) != 2 {
		t.Fatal("local or missing external page")
	}
	for _, msg := range sink.got("status") {
		if msg["fingerprint"] != a.Fingerprint || msg["link"] == nil || msg["summary"] != nil || msg["text"] != nil || msg["agent_id"] != nil || msg["owner_id"] != nil || msg["group_name"] != nil {
			t.Fatalf("unsafe external payload %+v", msg)
		}
	}
	pol.ExternalOnly = false
	_, err = s.SetDuty(ctx, admin, p.ID, *pol)
	noDutyError(t, err)
	b, c := dutyAlert(t, s, n, "b"), dutyAlert(t, s, n, "b")
	s.notifyAsync = true
	s.notifyAggregate = true
	s.queue = nil
	s.planNotifications(ctx, []*model.AlertInstance{b, c}, nil)
	local := sink.got("local")
	if len(local) != 1 || len(sink.got("status")) != 4 || local[0]["agent_id"] != nil || local[0]["count"] != float64(2) || local[0]["links"] == nil {
		t.Fatalf("unsafe aggregate %+v", local)
	}
	if err := (channelNotifier{channel: &model.AlertChannel{Enabled: true, ChannelScope: model.ChannelScope{ProjectID: 1}}}).Notify(ctx, []byte(`{"project_id":2}`)); err == nil {
		t.Fatal("cross-project payload")
	}
}
func TestDutyInvestigationIdentityAndGaps(t *testing.T) {
	s, _, _, admin, p, n, advance := setup(t)
	ctx := t.Context()
	(*advance)(s.now().Truncate(time.Minute).Add(30 * time.Second))
	a := dutyAlert(t, s, n, "container_cpu_throttled")
	noDutyError(t, s.rules.UpdateInstance(ctx, a.ID, map[string]any{"target_label": "container_id", "target_value": "A", "evaluation_status": "no_data"}))
	var samples []model.MetricSample
	for j, row := range []struct {
		metric, tags string
		value        float64
	}{
		{a.Kind, "name=pod,container_id=A", 60}, {a.Kind, "container_id=B", 96}, {a.Kind, "container_id=A,container_id=B", 97}, {a.Kind, "", 99},
		{a.Kind, "container_id=A", 20}, {"container_cpu_usage", "container_id=A", 75}, {"cpu_usage", "cpu_id=all", 9}, {"cpu_usage", "cpu_id=1", 100},
	} {
		samples = append(samples, model.MetricSample{AgentID: n.ID, Metric: row.metric, Value: row.value, Tags: row.tags, TS: s.now().Add(-time.Duration(1+j) * time.Second)})
	}
	noDutyError(t, db.GetDB().Create(&samples).Error)
	for j, key := range []string{n.AgentUUID, "not-this-agent"} {
		noDutyError(t, s.pluginData.InsertEdgePlan(ctx, &model.EdgePlanRun{
			Plan: "snap", Kind: "diag_snapshot", ProjectID: p.ID, AgentID: n.ID, ObservedAt: s.now().Add(-3 * time.Minute),
			ReceivedAt: s.now(), Payload: []byte(fmt.Sprintf("PRIVATE-%d", j)), OK: true,
		}, key))
	}
	v, err := s.Investigate(ctx, admin, a.ID, "recent")
	noDutyError(t, err)
	b, _ := json.Marshal(v)
	if v.EdgeUnavailable || len(v.EdgePlans) != 1 || strings.Contains(string(b), "PRIVATE") {
		t.Fatal("unexpected offline evidence scope or leaked snapshot")
	}
	if len(v.Series) != 3 || !strings.Contains(v.Judgment, "无法判断") || !strings.Contains(v.Impact, "container_id=A") {
		t.Fatalf("bad summary %+v", v)
	}
	for j, peak := range []float64{60, 75, 9} {
		points := v.Series[j].Points
		if points[28] != nil || points[29] == nil || points[29].Value != peak {
			t.Fatalf("target contamination or false zero %+v", points)
		}
	}
	if v.Series[0].Points[29].Count != 2 {
		t.Fatal("incorrect sample count")
	}
	_, err = s.Investigate(ctx, dutyUser(t, 0, "outsider"), a.ID, "")
	mustBeDenied(t, err)
	(*advance)(s.now().Add(time.Hour))
	v, err = s.Investigate(ctx, admin, a.ID, "")
	noDutyError(t, err)
	if v.Series[0].Status != "no_data" || len(v.EdgePlans) != 0 {
		t.Fatal("old points in recent view")
	}
	v, err = s.Investigate(ctx, admin, a.ID, "trigger")
	noDutyError(t, err)
	if v.Series[0].Status != "ok" || len(v.EdgePlans) != 1 {
		t.Fatal("lost trigger window")
	}
	noDutyError(t, db.GetDB().Model(&model.Agent{}).Where("id = ?", n.ID).Update("project_id", p.ID+1).Error)
	v, err = s.Investigate(ctx, admin, a.ID, "trigger")
	noDutyError(t, err)
	if v.Series[0].Status != "unbound" {
		t.Fatal("transferred node visibility")
	}
}

func TestDutyPolicyReconcilesOpenCasesWithoutReplaying(t *testing.T) {
	s, _, _, admin, p, n, advance := setup(t)
	s.notify = nil
	ctx := t.Context()
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID, GroupName: "orders"}, "orders")
	a := dutyAlert(t, s, n, "unclaimed")
	b := dutyAlert(t, s, n, "claimed")
	_, err := s.Act(ctx, admin, p.ID, b.IncidentID, DutyAction{Action: "claim", Version: 1})
	noDutyError(t, err)
	get := func(a *model.AlertInstance) *model.Incident {
		i, err := s.rules.Incident(ctx, p.ID, a.IncidentID)
		noDutyError(t, err)
		return i
	}
	timed := model.DutyPolicy{DefaultGroup: "first", EscalationGroup: "back", ClaimTimeoutSec: 30}
	policy, err := s.SetDuty(ctx, admin, p.ID, timed)
	noDutyError(t, err)
	view, err := s.Duty(ctx, admin, p.ID)
	noDutyError(t, err)
	if view.ActiveChannels != 1 || view.DefaultChannels != 0 || view.EscalationChannels != 0 {
		t.Fatalf("unroutable project masked: %+v", view)
	}
	first, second := get(a), get(b)
	if first.GroupName != "first" || first.Version != 2 || first.ClaimBy == nil || !first.ClaimBy.Equal(s.now().Add(30*time.Second)) ||
		second.OwnerID != admin.ID || second.ClaimBy != nil || len(sink.got("orders")) != 0 {
		t.Fatalf("pending=%+v claimed=%+v", first, second)
	}
	(*advance)(s.now().Add(15 * time.Second))
	policy, err = s.SetDuty(ctx, admin, p.ID, *policy)
	noDutyError(t, err)
	if after := get(a); after.Version != 2 || !first.ClaimBy.Equal(*after.ClaimBy) {
		t.Fatal("unchanged save reset a live deadline")
	}
	_, err = s.Act(ctx, admin, p.ID, b.IncidentID, DutyAction{Action: "transfer", Version: second.Version, GroupName: "orders"})
	noDutyError(t, err)
	_, err = s.SetDuty(ctx, admin, p.ID, model.DutyPolicy{DefaultGroup: "outside", ExternalOnly: true, Version: policy.Version})
	noDutyError(t, err)
	(*advance)(s.now().Add(time.Minute))
	noDutyError(t, s.EscalateDue(ctx))
	if get(a).ClaimBy != nil || get(a).GroupName != "outside" || get(b).ClaimBy != nil || get(b).GroupName != "orders" {
		t.Fatal("stale escalation or lost transfer")
	}
	_, err = s.SetDuty(ctx, admin, p.ID, *policy)
	mustBeDenied(t, err)
	if get(a).GroupName != "outside" {
		t.Fatal("stale policy mutated open cases")
	}
}

func TestDutyRecoveredEventHonorsExpiredMaintenance(t *testing.T) {
	s, _, _, admin, p, n, advance := setup(t)
	s.notify = nil
	ctx := t.Context()
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID}, "local")
	m, err := s.Mute(ctx, admin, p.ID, model.AlertSilence{Reason: "known outage", StartsAt: s.now(), EndsAt: s.now().Add(20 * time.Second)}, true)
	noDutyError(t, err)
	(*advance)(s.now().Add(time.Second))
	a := dutyAlert(t, s, n, "maintenance")
	(*advance)(s.now().Add(10 * time.Second))
	noDutyError(t, s.Unmute(ctx, admin, p.ID, m.ID))
	b := dutyAlert(t, s, n, "after")
	(*advance)(s.now().Add(time.Minute))
	noDutyError(t, s.recoverRoutes(ctx))
	noDutyError(t, s.recoverRoutes(ctx))
	rows, err := s.Deliveries(ctx, admin, p.ID, 0, a.ID, 0)
	noDutyError(t, err)
	if len(rows) != 1 || rows[0].Status != "silenced" || rows[0].SilenceID != m.ID || len(sink.got("local")) != 1 || sink.got("local")[0]["alert_id"] != float64(b.ID) {
		t.Fatalf("late page after recovery: %+v %v", rows, sink.got("local"))
	}
}

func TestDutyMachineCannotAssumeHumanOwnership(t *testing.T) {
	s, _, _, admin, p, n, _ := setup(t)
	a := dutyAlert(t, s, n, "test")
	account := &model.ServiceAccount{ID: admin.ID, Name: "ops", Scopes: "admin"}
	ctx := authsvc.WithServiceAccount(t.Context(), account)
	principal, _ := authsvc.ServiceAccountPrincipal(account)
	_, err := s.Act(ctx, principal, p.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
	mustBeDenied(t, err)
	_, _, err = s.ListIncidents(ctx, principal, p.ID, "mine", 1, 20)
	mustBeDenied(t, err)
	row, err := s.Act(t.Context(), admin, p.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
	noDutyError(t, err)
	if row.OwnerID != admin.ID {
		t.Fatalf("lost human owner %+v", row)
	}
}

func TestDutyInvestigationTemplatesSeparateReplayAndCollection(t *testing.T) {
	for _, test := range []struct{ kind, scope, second, third string }{
		{"container_cpu_throttled", "容器", "container_cpu_usage", "cpu_usage"},
		{"cpu.cgroup_throttled_ratio", "回放", "cpu.host_usage_percent", "sched.runqlat_p99_ms"},
	} {
		a := &model.AlertInstance{Source: model.AlertSourceMetric, Value: 52.5, Threshold: 20, Kind: test.kind, EvaluationStatus: evalBreached, AgentID: 1}
		if test.kind == "container_cpu_throttled" {
			a.TargetLabel = "container_id"
			a.TargetValue = "target-A"
		}
		v := describeInvestigation(a)
		if !strings.Contains(v.Judgment, test.scope) || !strings.Contains(v.Judgment, "52.5%") || !strings.Contains(v.Judgment, "20%") ||
			len(v.Series) != 3 || v.Series[0].Target != a.TargetValue || v.Series[1].Metric != test.second || v.Series[2].Metric != test.third {
			t.Fatalf("wrong template %+v", v)
		}
	}
	s, _, _, admin, _, n, _ := setup(t)
	a := dutyAlert(t, s, n, "disk_util")
	v, err := s.Investigate(t.Context(), admin, a.ID, "recent")
	noDutyError(t, err)
	for _, p := range v.Series {
		if p.Status != "ambiguous" {
			t.Errorf("mixed device series: %+v", p)
		}
	}
}

func TestDutyGroupedRetryKeepsEveryIDWithoutFirstTarget(t *testing.T) {
	items := []*model.AlertDelivery{
		{ID: 51, AlertID: 11, IncidentID: 1, ProjectID: 7, ChannelID: 22, PayloadJSON: `{"project_id":7,"alert_id":11,"rule_id":9,"rule_name":"cpu","threshold":61,"state":"firing","event":"firing","agent_id":6,"fingerprint":"first","fired_at":"yesterday","link":"single","diagnosis_status":"waiting","suppressed_reason":"no_permission","summary":"private","owner_id":8,"target_value":"a"}`},
		{ID: 64, AlertID: 12, IncidentID: 2, ProjectID: 7, ChannelID: 22, PayloadJSON: `{"project_id":7,"alert_id":12,"rule_id":9,"rule_name":"cpu","threshold":53,"state":"firing","event":"firing","link":"second"}`},
	}
	body, err := deliveryBody(items)
	noDutyError(t, err)
	var group map[string]any
	noDutyError(t, json.Unmarshal(body, &group))
	for _, k := range []string{"agent_id", "fired_at", "delivery_id", "fingerprint", "suppressed_reason", "owner_id", "target_value", "alert_id", "threshold", "diagnosis_status"} {
		if _, exists := group[k]; exists {
			t.Fatalf("single field %s in group %s", k, body)
		}
	}
	for k, expected := range map[string]string{"alert_ids": "[11 12]", "delivery_ids": "[51 64]", "rule_id": "9", "rule_name": "cpu", "link": caseLink(7, 0, 0), "links": fmt.Sprint([]string{caseLink(7, 1, 11), caseLink(7, 2, 12)})} {
		if fmt.Sprint(group[k]) != expected {
			t.Fatalf("incorrect %s in %s", k, body)
		}
	}
	text := noticeFromPayload(body).Text
	if !strings.Contains(text, "#11、#12") || strings.Contains(text, "观测值") || strings.Contains(text, "private") {
		t.Fatal(text)
	}
	single, err := deliveryBody(items[1:])
	noDutyError(t, err)
	if !strings.Contains(string(single), `"delivery_id":64`) {
		t.Fatal(string(single))
	}
	items[1].StatusOnly = true
	if _, err = deliveryBody(items); err == nil {
		t.Error("status channel aggregated")
	}
	items[1].StatusOnly = false
	items[1].ProjectID = 8
	if _, err = deliveryBody(items); err == nil {
		t.Error("project combined")
	}
}

func TestDutyQueuePreviewsBeforeClaimAcrossPages(t *testing.T) {
	s, _, _, admin, p, n, clock := setup(t)
	ctx := t.Context()
	start := s.now()
	a := dutyAlert(t, s, n, "container_cpu_throttled")
	noDutyError(t, db.GetDB().Model(a).Updates(map[string]any{"target_label": "container_id", "target_value": "orders-1", "detail_json": "private payload"}).Error)
	foreign := *n
	foreign.ProjectID++
	dutyAlert(t, s, &foreign, "foreign-project")
	other := *n
	other.AgentUUID = "different-uuid"
	dutyAlert(t, s, &other, "wrong-uuid")
	other = *n
	other.ID++
	dutyAlert(t, s, &other, "wrong-node")
	closed := dutyAlert(t, s, n, "already-closed")
	_, err := s.Act(ctx, admin, p.ID, closed.IncidentID, DutyAction{Action: "close", Version: 1, Note: "recorded"})
	noDutyError(t, err)
	(*clock)(start.Add(10 * time.Minute))
	b := dutyAlert(t, s, n, "disk_util")
	(*clock)(start.Add(10*time.Minute + time.Second))
	dutyAlert(t, s, n, "too-late")
	(*clock)(start.Add(25 * time.Minute))
	claimed, err := s.Act(ctx, admin, p.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
	noDutyError(t, err)
	rows, total, err := s.ListIncidents(ctx, admin, p.ID, "mine", 1, 1)
	noDutyError(t, err)
	if total != 1 || len(rows) != 1 || rows[0].ID != a.IncidentID || rows[0].Preview == nil {
		t.Fatalf("missing queue row %+v", rows)
	}
	v := rows[0].Preview
	if v.AlertCount != 1 || v.ActiveCount != 1 || v.TargetLabel != "container_id" || v.TargetValue != "orders-1" || v.AlertID != a.ID || !v.FiredAt.Equal(start) || v.More || len(v.Peers) != 1 || v.Peers[0].IncidentID != b.IncidentID || v.Peers[0].AlertID != b.ID {
		t.Fatalf("incorrect cross-page preview %+v", v)
	}
	raw, err := json.Marshal(rows)
	noDutyError(t, err)
	for _, hidden := range []string{"private", "original", "different-uuid", "foreign-project", "too-late", "resource_id", "evidence_json", "already-closed"} {
		if strings.Contains(string(raw), hidden) {
			t.Fatalf("unexpected preview data %q", hidden)
		}
	}
	_, _, err = s.ListIncidents(ctx, dutyUser(t, 0, "noaccess"), p.ID, "open", 1, 1)
	mustBeDenied(t, err)
	_, err = s.Act(ctx, admin, p.ID, a.IncidentID, DutyAction{Action: "merge", Version: claimed.Version, RelatedID: b.IncidentID, RelatedVersion: 1, Note: "compare"})
	noDutyError(t, err)
	noDutyError(t, db.GetDB().Model(b).UpdateColumn("state", model.AlertStateResolved).Error)
	rows, _, err = s.ListIncidents(ctx, admin, p.ID, "mine", 1, 1)
	noDutyError(t, err)
	v = rows[0].Preview
	if v == nil || v.AlertCount != 2 || v.ActiveCount != 1 || v.AlertID != b.ID || v.State != model.AlertStateResolved {
		t.Fatalf("group must show both total and active alerts %+v", v)
	}
	noDutyError(t, db.GetDB().Where("incident_id=?", a.IncidentID).Delete(&model.AlertInstance{}).Error)
	rows, _, err = s.ListIncidents(ctx, admin, p.ID, "mine", 1, 1)
	noDutyError(t, err)
	if len(rows) != 1 || rows[0].Preview != nil {
		t.Fatal("retained case should have no live preview")
	}
}

func TestDutyQueuePreviewLimitsPerIncident(t *testing.T) {
	s, _, _, admin, p, n, _ := setup(t)
	ctx := t.Context()
	for j := 0; j < 101; j++ {
		dutyAlert(t, s, n, fmt.Sprintf("symptom-%03d", j))
	}
	rows, total, err := s.ListIncidents(ctx, admin, p.ID, "open", 1, 100)
	noDutyError(t, err)
	if total != 101 || len(rows) != 100 {
		t.Fatal(total, len(rows))
	}
	for _, row := range rows {
		v := row.Preview
		if v == nil || !v.More || len(v.Peers) != 3 {
			t.Fatalf("preview is not independently bounded: %+v", v)
		}
		seen := map[uint64]bool{row.ID: true}
		for _, peer := range v.Peers {
			if seen[peer.IncidentID] {
				t.Fatal("duplicate/self candidate")
			}
			seen[peer.IncidentID] = true
		}
	}
	tail, total, err := s.ListIncidents(ctx, admin, p.ID, "open", 2, 100)
	noDutyError(t, err)
	if total != 101 || len(tail) != 1 || tail[0].Preview.Peers[0].IncidentID != rows[0].ID {
		t.Fatal("end of queue lost preceding-page candidate")
	}
}
