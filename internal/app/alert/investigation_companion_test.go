package alert

import (
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestDutyCompanionSameContainerAndSameMinute(t *testing.T) {
	s, _, _, admin, _, n, _ := setup(t)
	ctx := t.Context()
	a := dutyAlert(t, s, n, "container_cpu_throttled")
	noDutyError(t, s.rules.UpdateInstance(ctx, a.ID, map[string]any{"target_label": "container_id", "target_value": "A"}))
	now := s.now().Truncate(time.Minute)
	put := func(name, tags string, value float64, ago int) {
		ts := now.Add(-time.Duration(ago) * time.Minute)
		sample := model.MetricSample{AgentID: n.ID, Metric: name, Tags: tags, Value: value, TS: ts, TSUnix: ts.Unix()}
		noDutyError(t, db.GetDB().Create(&sample).Error)
	}
	put("container_cpu_throttled", "container_id=A", 60, 0)
	put("container_checkout_p95_ms", "container_id=B", 34, 0)
	put("container_checkout_p95_ms", "container_id=A,container_id=B", 5, 0)
	put("container_checkout_p95_ms", "", 11, 0)
	v, err := s.Investigate(ctx, admin, a.ID, "recent")
	noDutyError(t, err)
	if len(v.Comparisons) != 0 {
		t.Fatal("created companion evidence from another container")
	}
	put("container_checkout_p95_ms", "role=worker,container_id=A", 180, 5)
	put("container_checkout_rps", "container_id=A", 4, 0)
	put("container_checkout_rps", "container_id=B", 999, 0)
	v, err = s.Investigate(ctx, admin, a.ID, "recent")
	noDutyError(t, err)
	if len(v.Series) != 3 || v.Series[0].Points[29] == nil || len(v.Comparisons) != 2 {
		t.Fatalf("missing series %+v", v)
	}
	latency, rate := v.Comparisons[0], v.Comparisons[1]
	if latency.Metric != "container_checkout_p95_ms" || latency.Label != "container_id" || latency.Target != "A" ||
		latency.Points[24] == nil || latency.Points[24].Value != 180 || latency.Points[29] != nil ||
		rate.Metric != "container_checkout_rps" || rate.Target != "A" || rate.Points[29] == nil || rate.Points[29].Value != 4 {
		t.Fatal("mixed P95 or load across the gap, target, or dimension")
	}
	noDutyError(t, s.rules.UpdateInstance(ctx, a.ID, map[string]any{"resource_id": "old-node"}))
	v, err = s.Investigate(ctx, admin, a.ID, "recent")
	noDutyError(t, err)
	if len(v.Comparisons) != 0 || v.Series[0].Status != "unbound" {
		t.Fatal("reused identity after node replacement")
	}
}

func TestDutyMemoryCumulativeCounterKeepsOriginalIdentity(t *testing.T) {
	s, _, _, admin, _, n, _ := setup(t)
	ctx := t.Context()
	a := dutyAlert(t, s, n, "container_mem_limit")
	noDutyError(t, s.rules.UpdateInstance(ctx, a.ID, map[string]any{"target_label": "container_id", "target_value": "old"}))
	for i, cid := range []string{"old", "new"} {
		at := s.now().Truncate(time.Minute).Add(time.Duration(i-1) * time.Minute)
		noDutyError(t, db.GetDB().Create(&model.MetricSample{AgentID: n.ID, Metric: "container_mem_oom_kill_total",
			Tags: "container_id=" + cid, Value: float64(1 - i), TS: at, TSUnix: at.Unix()}).Error)
	}
	v, err := s.Investigate(ctx, admin, a.ID, "recent")
	noDutyError(t, err)
	if len(v.Comparisons) != 1 || v.Comparisons[0].Target != "old" ||
		v.Comparisons[0].Points[28] == nil || v.Comparisons[0].Points[28].Value != 1 ||
		v.Comparisons[0].Points[29] != nil || strings.Contains(v.Judgment, "触发 OOM") {
		t.Fatal("cumulative counter alone cannot explain termination or count a replacement as recovery")
	}
}

func TestDutyDatabaseComparisonDoesNotBlendNamedWriters(t *testing.T) {
	s, _, _, admin, _, n, _ := setup(t)
	ctx := t.Context()
	a := dutyAlert(t, s, n, "db_write_p99_ms")
	when := s.now().Truncate(time.Minute)
	keys := []string{"db_write_p99_ms", "db_lock_wait_p99_ms", "db_remote_ack_p99_ms", "db_write_per_sec"}
	for j, k := range keys {
		for cid, offset := range map[string]int{"primary": 0, "other": 5000} {
			noDutyError(t, db.GetDB().Create(&model.MetricSample{AgentID: n.ID, Metric: k, Tags: "name=" + cid,
				Value: float64(1 + j + offset), TS: when, TSUnix: when.Unix()}).Error)
		}
	}
	v, err := s.Investigate(ctx, admin, a.ID, "recent")
	noDutyError(t, err)
	for _, p := range v.Series {
		if p.Status != "ambiguous" || p.Points[29] != nil {
			t.Fatal("unbound database series mixed writers")
		}
	}
	noDutyError(t, s.rules.UpdateInstance(ctx, a.ID, map[string]any{"target_label": "name", "target_value": "primary"}))
	v, err = s.Investigate(ctx, admin, a.ID, "recent")
	noDutyError(t, err)
	if len(v.Series) != 3 || len(v.Comparisons) != 1 {
		t.Fatal("stages or throughput missing")
	}
	for j, row := range append(v.Series, v.Comparisons...) {
		if row.Metric != keys[j] || row.Target != "primary" || row.Points[29] == nil || row.Points[29].Value != float64(j+1) {
			t.Fatalf("wrong timing for %s", keys[j])
		}
	}
	for _, key := range keys[:3] {
		a.Kind = key
		a.TargetLabel = "name"
		a.TargetValue = "primary"
		a.EvaluationStatus = evalBreached
		d := describeInvestigation(a)
		if len(d.Series) != 3 || d.Series[0].Metric != key || !strings.Contains(d.NextStep, "锁") {
			t.Fatal("no scoped write path")
		}
	}
}
