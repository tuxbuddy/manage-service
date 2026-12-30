package alert

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestDutyEvaluationDay drives every evaluation of one logical day. It tests
// state transitions, not wall-clock endurance, throughput or process recovery.
func TestDutyEvaluationDay(t *testing.T) {
	if os.Getenv("DUTY_DAY_PROFILE") != "1" {
		t.Skip("opt-in 1440 round evaluation profile")
	}
	started := time.Now()
	s, link, sink, user, p, first, clock := setup(t)
	ctx := t.Context()
	g := db.GetDB()
	nodes := []*model.Agent{first}
	base := s.now().Truncate(time.Minute).Add(-24 * time.Hour)
	(*clock)(base)
	for i := 2; i <= 3; i++ {
		a := &model.Agent{AgentUUID: fmt.Sprintf("day-%d", i), ProjectID: p.ID, Hostname: fmt.Sprintf("day-%d", i),
			MAC: fmt.Sprintf("02:33:10:88:1a:%02d", i), IP: fmt.Sprintf("192.0.2.%d", i), Status: model.AgentStatusAllowed, AgentInstalled: true, RegisteredAt: base, LastSeenAt: base}
		noDutyError(t, dao.NewAgentRepository().Create(ctx, a))
		nodes = append(nodes, a)
	}
	s.autoResolve = true
	rule, err := s.CreateRule(ctx, user, p.ID, RuleInput{Name: "day", Source: "metric", Kind: "container_cpu_throttled", Threshold: 20, DurationSec: 60, CooldownSec: 600})
	noDutyError(t, err)
	repo := dao.NewMetricRepository()
	entered, rounds, writes := 0, 0, 0
	for tick := 0; tick < 24*60; tick++ {
		ts := base.Add(time.Duration(tick+1) * time.Minute)
		(*clock)(ts)
		minute := tick % 60
		active := tick / 60 % len(nodes)
		var samples []*model.MetricSample
		for j, node := range nodes {
			for _, target := range []string{"cart", "orders"} {
				if active == j && target == "cart" && minute >= 9 && minute <= 11 {
					continue
				}
				val := float64(3 + tick%6)
				if active == j && ((target == "cart" && minute >= 2 && minute < 9) || (target == "orders" && minute >= 32 && minute < 37)) {
					val = 60
				}
				samples = append(samples, &model.MetricSample{AgentID: node.ID, Metric: rule.Kind, TS: ts.Add(-time.Second), Value: val, Tags: "container_id=" + target})
			}
			samples = append(samples, &model.MetricSample{AgentID: node.ID, Metric: "cpu_usage", TS: ts.Add(-time.Second), Value: 12, Tags: "cpu_id=all"})
		}
		noDutyError(t, repo.Insert(ctx, samples))
		writes += len(samples)
		expected := 0
		if minute == 2 || minute == 32 {
			expected = 1
			entered++
		}
		mustRound(t, s, expected)
		rounds++
		if minute == 4 {
			// A second scan of the same input must not create another alert or event.
			mustRound(t, s, 0)
			rounds++
		}
		var n int64
		noDutyError(t, g.Model(&model.AlertRule{}).Where("id = ? AND last_evaluation = ? AND last_evaluated_at = ?", rule.ID, "evaluated", ts).Count(&n).Error)
		if n != 1 {
			t.Fatalf("coverage gap at minute %d", tick)
		}
		if minute == 11 {
			a, e := s.rules.LatestTargetInstance(ctx, rule, nodes[active], "container_id", "cart", true)
			if e != nil || a == nil || a.ResolvedAt != nil || a.EvaluationStatus != evalMissing {
				t.Fatalf("gap resolved at %d: %+v err=%v", tick, a, e)
			}
		}
		if minute == 59 {
			if alertsCount(t, ctx) != int64(entered) || sink.count() != entered*2 {
				t.Fatalf("hour %d alerts=%d sends=%d", tick/60, alertsCount(t, ctx), sink.count())
			}
			noDutyError(t, g.Model(&model.AlertInstance{}).Where("state=? AND resolution_reason=?", "resolved", "observed").Count(&n).Error)
			if n != int64(entered) {
				t.Fatalf("hour %d resolved=%d expected=%d", tick/60, n, entered)
			}
			if tick/60 == 7 || tick/60 == 15 {
				next := newService(link, sink)
				next.now = s.now
				next.autoResolve = true
				s = next
			}
		}
	}
	for _, name := range []string{"fire", "resolve", "auto_diagnose_suppressed"} {
		var n int64
		noDutyError(t, g.Model(&model.AuditLog{}).Where("resource_type=? AND path=?", "alert_instance", "/api/v1/alerts/"+name).Distinct("resource_id").Count(&n).Error)
		if n != int64(entered) {
			t.Fatalf("%s distinct audit subjects=%d expected=%d", name, n, entered)
		}
	}
	audit := auditCount(t, ctx, "alert_instance")
	if audit != int64(entered*3) {
		t.Fatalf("duplicate audits %d", audit)
	}
	var events int64
	noDutyError(t, g.Model(&model.IncidentEvent{}).Where("action=?", "opened").Count(&events).Error)
	if events != int64(entered) {
		t.Fatalf("open events=%d", events)
	}
	out, err := json.Marshal(map[string]any{"driver": "synthetic clock, in-memory SQLite, test notification sink", "minutes": 1440, "rounds": rounds, "agents": len(nodes), "samples": writes, "alerts": entered, "resolved": entered, "notifications": sink.count(), "lifecycle_audits": entered * 2, "suppression_audits": entered, "total_alert_audits": audit, "opened_events": events, "actor_reinitializations": 2, "missing_data_windows": 24, "coverage_gaps": 0, "wall_ms": time.Since(started).Milliseconds()})
	noDutyError(t, err)
	t.Logf("DUTY_DAY_RESULT %s", out)
}
