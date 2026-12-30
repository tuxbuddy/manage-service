package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	taskpkg "github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func mustRound(t *testing.T, s *Service, want int) {
	t.Helper()
	n, err := s.EvaluateOnce(context.Background())
	if n != want || err != nil {
		t.Fatalf("fired=%d want %d, err=%v", n, want, err)
	}
}

// Regression for the global limit: #501 in one project, then #1001 in another.
// No earlier rule needs to be disabled to make room.
func TestCoverageAcrossRulePages(t *testing.T) {
	svc, _, notify, user, project, agent, clock := setup(t)
	ctx := context.Background()
	now := svc.now()
	other := &model.Project{Name: "other-project", OwnerID: user.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, other, &model.ProjectMember{UserID: user.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	second := &model.Agent{AgentUUID: "agent-other", ProjectID: other.ID, Hostname: "node-2", MAC: "ab:bc:cd:de:ef:00",
		IP: "10.0.0.11", Status: model.AgentStatusAllowed, AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	var rules []model.AlertRule
	for i := 1; i <= 1001; i++ {
		threshold := 90.0
		pid := project.ID
		if i == 501 || i == 1001 {
			threshold = 20
		}
		if i > 501 {
			pid = other.ID
		}
		rules = append(rules, model.AlertRule{Name: fmt.Sprintf("rule-%04d", i), ProjectID: pid, Source: "metric", Kind: "cpu_usage",
			Threshold: threshold, DurationSec: 300, Enabled: true, CreatedAt: now, UpdatedAt: now})
	}
	store := db.GetDB()
	if err := store.CreateInBatches(rules, 100).Error; err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 60, now)
	insertMetricSample(t, ctx, second.ID, "cpu_usage", 50, now)
	start := time.Now()
	mustRound(t, svc, 2)
	t.Logf("1001 enabled rules in two projects took %s", time.Since(start))
	var instances []model.AlertInstance
	if err := store.Order("id").Find(&instances).Error; err != nil {
		t.Fatal(err)
	}
	if len(instances) != 2 || instances[0].RuleID != rules[500].ID || instances[0].AgentID != agent.ID || instances[1].RuleID != rules[1000].ID || instances[1].AgentID != second.ID {
		t.Fatalf("wrong tail results: %+v", instances)
	}
	for _, advance := range []time.Duration{time.Minute, 2 * time.Minute} {
		(*clock)(now.Add(advance))
		mustRound(t, svc, 0)
		var n int64
		if err := store.Model(&model.AlertRule{}).Where("last_evaluation = ? AND last_evaluated_at = ?", "evaluated", svc.now()).Count(&n).Error; err != nil || n != 1001 {
			t.Fatalf("evaluated=%d, err=%v", n, err)
		}
	}
	if notify.count() != 2 {
		t.Fatal("duplicates on repeat scan")
	}
	coverage := func(id uint64) (*dao.RuleCoverage, error) {
		page, err := svc.ListRulePage(ctx, user, id, 1, 20)
		if err != nil {
			return nil, err
		}
		if len(page.List) != 20 {
			t.Fatal("unexpected visible page size")
		}
		return page.Coverage, nil
	}
	for projectID, want := range map[uint64]int64{project.ID: 501, other.ID: 500} {
		got, err := coverage(projectID)
		if err != nil || got.Recent != want || got.Enabled != want || got.Pending+got.Failed+got.Overdue != 0 {
			t.Fatalf("coverage=%+v err=%v", got, err)
		}
	}
	(*clock)(now.Add(6 * time.Minute))
	got, err := coverage(project.ID)
	if err != nil || got.Overdue != 501 || got.Recent != 0 {
		t.Fatalf("overdue=%+v err=%v", got, err)
	}
	if err := svc.rules.UpdateRule(ctx, rules[0].ID, map[string]any{"enabled": false}); err != nil {
		t.Fatal(err)
	}
	mustRound(t, svc, 0)
	got, err = coverage(project.ID)
	if err != nil || got.Enabled != 500 || got.NoData != 500 {
		t.Fatalf("no data=%+v err=%v", got, err)
	}
}

// First 100 tasks keep running. A finished task past that page must still be
// synchronized. All 501 firing targets must be observed even as rows resolve.
func TestOpenAndDiagnosingBeyondFirstPage(t *testing.T) {
	svc, link, notify, user, p, agent, clock := setup(t)
	svc.autoResolve = true
	ctx := context.Background()
	now := svc.now()
	rule, err := svc.CreateRule(ctx, user, p.ID, RuleInput{Name: "targets", Source: "metric", Kind: "container_cpu_throttled", Threshold: 20, DurationSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	var rows []model.AlertInstance
	var samples []*model.MetricSample
	for i := 1; i <= 601; i++ {
		targetID := fmt.Sprintf("ctr-%d", i)
		row := model.AlertInstance{RuleID: rule.ID, RuleName: rule.Name, ProjectID: p.ID, AgentID: agent.ID, ResourceID: agent.AgentUUID,
			Kind: rule.Kind, Source: rule.Source, Threshold: rule.Threshold, TargetLabel: "container_id", TargetValue: targetID,
			FiredAt: now, State: model.AlertStateFiring, EvaluationStatus: evalBreached, LastSampleUnix: now.Unix()}
		if i <= 101 {
			row.State = model.AlertStateDiagnosing
			row.DiagnosisTaskID = uint64(i)
		}
		rows = append(rows, row)
		for _, d := range []int{10, 20} {
			samples = append(samples, &model.MetricSample{AgentID: agent.ID, Metric: rule.Kind, Value: 10, TS: now.Add(time.Duration(d) * time.Second), Tags: "container_id=" + targetID})
		}
	}
	link.setFinished(101, taskpkg.StateSucceeded)
	if err := db.GetDB().CreateInBatches(rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := dao.NewMetricRepository().Insert(ctx, samples); err != nil {
		t.Fatal(err)
	}
	(*clock)(now.Add(10 * time.Second))
	mustRound(t, svc, 0)
	last, err := svc.rules.GetInstance(ctx, rows[100].ID)
	if err != nil || last.State != model.AlertStateFiring || last.DiagnosisStatus != "succeeded" || last.MissRounds != 1 {
		t.Fatalf("101st diagnosis: %+v err=%v", last, err)
	}
	(*clock)(now.Add(20 * time.Second))
	mustRound(t, svc, 0)
	var n int64
	if err := db.GetDB().Model(&model.AlertInstance{}).Where("state = ? AND resolution_reason = ?", "resolved", "observed").Count(&n).Error; err != nil || n != 501 || notify.count() != 501 {
		t.Fatalf("resolved=%d notifications=%d err=%v", n, notify.count(), err)
	}
}

func TestScopedBreachEvidenceAndRecovery(t *testing.T) {
	svc, _, notify, user, p, agent, clock := setup(t)
	svc.autoResolve = true
	ctx := context.Background()
	now := svc.now()
	rule, err := svc.CreateRule(ctx, user, p.ID, RuleInput{Name: "throttle", Source: "metric", Kind: "container_cpu_throttled", Threshold: 20, DurationSec: 60, CooldownSec: 900})
	if err != nil || rule.GroupBy != "container_id" {
		t.Fatalf("rule=%+v err=%v", rule, err)
	}
	add := func(ts time.Time, name string, v float64) {
		t.Helper()
		if err := dao.NewMetricRepository().Insert(ctx, []*model.MetricSample{{AgentID: agent.ID, Metric: rule.Kind, Value: v,
			TS: ts, Tags: "pod_uid=P,container_id=" + name + ",private=never-copy"}}); err != nil {
			t.Fatal(err)
		}
	}
	add(now, "A", 60)
	add(now, "a", 40)
	mustRound(t, svc, 2)
	mustRound(t, svc, 0)
	get := func(id string, open bool) *model.AlertInstance {
		t.Helper()
		row, err := svc.rules.LatestTargetInstance(ctx, rule, agent, "container_id", id, open)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	a, b := get("A", true), get("a", true)
	if a.ID == b.ID || a.Value != 60 || b.Value != 40 || !json.Valid([]byte(a.EvidenceJSON)) || !strings.Contains(a.EvidenceJSON, `"container_id":"A"`) || strings.Contains(a.EvidenceJSON, "never-copy") || strings.Contains(a.EvidenceJSON, `"container_id":"a"`) {
		t.Fatalf("mixed targets: %+v %+v", a, b)
	}
	for _, sec := range []int{70, 80} {
		ts := now.Add(time.Duration(sec) * time.Second)
		(*clock)(ts)
		add(ts, "a", 0)
		mustRound(t, svc, 0)
	}
	if got := get("A", true); got.EvaluationStatus != evalMissing || got.ResolvedAt != nil || got.MissRounds > 0 {
		t.Fatalf("missing A resolved: %+v", got)
	}
	if got := get("a", false); got.State != model.AlertStateResolved || got.ResolutionReason != "observed" {
		t.Fatalf("normal a did not recover: %+v", got)
	}
	add(svc.now(), "a", 50) // same target still cooling down
	add(svc.now(), "replacement", 55)
	mustRound(t, svc, 1)
	if get("replacement", true).Value != 55 || notify.count() != 4 {
		t.Fatal("cooldown crossed instance boundary")
	}
}

func TestExternalResolutionBoundToProjectAndOccurrence(t *testing.T) {
	svc, _, notify, user, project, _, _ := setup(t)
	ctx := context.Background()
	svc.autoResolve = true
	other := &model.Project{Name: "other", OwnerID: user.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, other, &model.ProjectMember{UserID: user.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	now := svc.now()
	send := func(pid uint64, status string, at time.Time) string {
		t.Helper()
		event := amAlert("shared-fingerprint", status, map[string]string{"project_id": itoa(pid), "alertname": "cpu"}, nil)
		event.StartsAt = at
		result, err := svc.IngestExternal(ctx, []InboundAlert{event})
		if err != nil || len(result.Results) != 1 {
			t.Fatalf("ingest: %+v err=%v", result, err)
		}
		return result.Results[0].Action
	}
	if send(project.ID, "firing", now) != "created" || send(other.ID, "firing", now) != "created" {
		t.Fatal("cross-project fingerprint collision")
	}
	mustRound(t, svc, 0)
	mustRound(t, svc, 0)
	if send(project.ID, "resolved", now.Add(-time.Hour)) != "skipped" || notify.count() != 2 {
		t.Fatal("stale event closed current alert")
	}
	if send(project.ID, "resolved", now) != "resolved" || send(project.ID, "resolved", now) != "skipped" || notify.count() != 3 {
		t.Fatal("resolution not idempotent")
	}
	got := latestAlert(t, ctx)
	if got.ProjectID != other.ID || got.State != model.AlertStateFiring || got.ResolvedAt != nil {
		t.Fatalf("wrong project: %+v", got)
	}
}

func TestMissingStaleFailedAndSkippedRoundsBreakRecovery(t *testing.T) {
	svc, _, notify, user, p, agent, clock := setup(t)
	svc.autoResolve = true
	ctx := context.Background()
	now := svc.now()
	rule, err := svc.CreateRule(ctx, user, p.ID, RuleInput{Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, rule.Kind, 99, now)
	mustRound(t, svc, 1)
	check := func(status string, count int) {
		t.Helper()
		row := latestAlert(t, ctx)
		if row.EvaluationStatus != status || row.MissRounds != count || row.ResolvedAt != nil || row.State != "firing" || notify.count() != 1 {
			t.Fatalf("want %s/%d, got %+v notifications=%d", status, count, row, notify.count())
		}
	}
	normal := func(seconds int) {
		t.Helper()
		(*clock)(now.Add(time.Duration(seconds) * time.Second))
		insertMetricSample(t, ctx, agent.ID, rule.Kind, 10, svc.now())
		mustRound(t, svc, 0)
	}
	normal(70)
	check(evalHealthy, 1)
	(*clock)(now.Add(80 * time.Second))
	mustRound(t, svc, 0)
	check(evalStale, 0)
	normal(90)
	check(evalHealthy, 1)
	(*clock)(now.Add(160 * time.Second))
	mustRound(t, svc, 0)
	check(evalMissing, 0)
	normal(170)
	check(evalHealthy, 1)
	// Simulate a real metric-store failure, leaving the control plane available.
	store := db.GetDB()
	if err := store.Migrator().RenameTable("metric_samples", "metric_samples_offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EvaluateOnce(ctx); err == nil {
		t.Fatal("metric query error was swallowed")
	}
	check(evalError, 0)
	got, err := svc.ListRulePage(ctx, user, p.ID, 1, 20)
	if err != nil || got.Coverage.Failed != 1 {
		t.Fatalf("query error missing from coverage: %+v err=%v", got, err)
	}
	if err := store.Migrator().RenameTable("metric_samples_offline", "metric_samples"); err != nil {
		t.Fatal(err)
	}
	normal(180)
	check(evalHealthy, 1)
	if err := svc.rules.UpdateRule(ctx, rule.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatal(err)
	}
	mustRound(t, svc, 0)
	check(evalSkipped, 0)
	if err := svc.rules.UpdateRule(ctx, rule.ID, map[string]any{"enabled": true}); err != nil {
		t.Fatal(err)
	}
	normal(190)
	check(evalHealthy, 1)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.EvaluateOnce(canceled); err == nil {
		t.Fatal("canceled round passed")
	}
	normal(200)
	check(evalHealthy, 1)
	normal(210)
	if got := latestAlert(t, ctx); got.ResolvedAt == nil || got.ResolutionReason != "observed" || notify.count() != 2 {
		t.Fatalf("positive control: %+v", got)
	}
	mustRound(t, svc, 0)
	if notify.count() != 2 {
		t.Fatal("duplicate recovery notice")
	}
}

func TestManualCloseWinsOverLateObservation(t *testing.T) {
	svc, _, notify, user, p, agent, _ := setup(t)
	ctx := context.Background()
	svc.autoResolve = true
	now := svc.now()
	row := &model.AlertInstance{ProjectID: p.ID, AgentID: agent.ID, ResourceID: agent.AgentUUID,
		State: "firing", Source: "metric", Kind: "cpu_usage", FiredAt: now.Add(-2 * time.Minute),
		EvaluationStatus: evalHealthy, MissRounds: 1, LastSampleUnix: now.Add(-time.Minute).Unix()}
	if err := svc.rules.CreateInstance(ctx, row); err != nil {
		t.Fatal(err)
	}
	closed, err := svc.CloseAlert(ctx, user, row.ID, "  工单 #123 跟进  ")
	if err != nil || closed.ClosedByID != user.ID || closed.CloseReason != "工单 #123 跟进" || closed.ResolvedAt != nil {
		t.Fatalf("manual close: %+v err=%v", closed, err)
	}
	if err := svc.observe(ctx, row, observation{evalHealthy, now.Unix()}, &evaluationRound{previous: map[uint64]int64{row.ID: row.LastSampleUnix}}); err != nil {
		t.Fatal(err)
	}
	closed, err = svc.CloseAlert(ctx, user, row.ID, "do not overwrite")
	if err != nil || closed.State != "closed" || closed.CloseReason != "工单 #123 跟进" || notify.count() != 1 {
		t.Fatalf("late worker or retry overwrote close: %+v", closed)
	}
	var payload map[string]any
	if err := json.Unmarshal(notify.sent[0], &payload); err != nil || payload["state"] != "closed" || payload["resolved_at"] != nil || !strings.Contains(noticeFromPayload(notify.sent[0]).Title, "人工关闭") {
		t.Fatalf("misleading notice: %v", payload)
	}
}

func TestExplicitlyDisabledRuleIsNeverEvaluated(t *testing.T) {
	svc, _, notify, user, project, node, _ := setup(t)
	ctx := context.Background()
	disabled := false
	rule, err := svc.CreateRule(ctx, user, project.ID, RuleInput{Name: "paused", Source: "metric", Kind: "cpu_usage", Threshold: 20, Enabled: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, node.ID, rule.Kind, 60, svc.now())
	mustRound(t, svc, 0)
	got, err := svc.ListRulePage(ctx, user, project.ID, 1, 10)
	if err != nil || rule.Enabled || len(got.List) != 1 || got.List[0].Enabled || got.List[0].LastEvaluatedAt != nil || got.Coverage.Enabled != 0 || notify.count() != 0 {
		t.Fatalf("disabled rule evaluated: %+v, err=%v", got, err)
	}
}

// A new comparator can say "healthy" while the original condition is still
// breached. It cannot clear that incident or share its cooldown.
func TestChangedPredicateCannotResolveOrSuppressAnotherIncident(t *testing.T) {
	svc, _, notify, user, project, node, clock := setup(t)
	svc.autoResolve = true
	ctx := context.Background()
	now := svc.now()
	input := RuleInput{Name: "cpu", Source: "metric", Kind: "cpu_usage", Comparator: "above", Threshold: 20, DurationSec: 60, CooldownSec: 900}
	rule, err := svc.CreateRule(ctx, user, project.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, node.ID, rule.Kind, 60, now)
	mustRound(t, svc, 1)
	first := latestAlert(t, ctx)
	update := func() {
		t.Helper()
		if _, err := svc.UpdateRule(ctx, user, rule.ID, input); err != nil {
			t.Fatal(err)
		}
	}
	input.Name = "renamed"
	update()
	mustRound(t, svc, 0)
	input.Comparator = "below"
	update()
	for _, sec := range []int{70, 80} {
		(*clock)(now.Add(time.Duration(sec) * time.Second))
		insertMetricSample(t, ctx, node.ID, rule.Kind, 60, svc.now())
		mustRound(t, svc, 0)
	}
	got, err := svc.rules.GetInstance(ctx, first.ID)
	if err != nil || got.State != "firing" || got.EvaluationStatus != evalSkipped || got.MissRounds != 0 || got.ResolvedAt != nil || notify.count() != 1 {
		t.Fatalf("changed condition resolved old incident: %+v, err=%v", got, err)
	}
	(*clock)(now.Add(150 * time.Second))
	insertMetricSample(t, ctx, node.ID, rule.Kind, 10, svc.now())
	mustRound(t, svc, 1)
	if next := latestAlert(t, ctx); next.ID == first.ID || next.Value != 10 || notify.count() != 2 {
		t.Fatalf("new condition suppressed: %+v", next)
	}
}

// A backfill can be newer than the last observed timestamp while already
// being too old to describe current health. A long evaluator pause also
// invalidates the previous vote.
func TestRecoveryRejectsLateBackfill(t *testing.T) {
	svc, _, notify, user, project, node, clock := setup(t)
	svc.autoResolve = true
	ctx := context.Background()
	now := svc.now().Truncate(time.Second)
	(*clock)(now)
	rule, err := svc.CreateRule(ctx, user, project.ID, RuleInput{Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 20, DurationSec: 300})
	if err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, node.ID, rule.Kind, 60, now)
	mustRound(t, svc, 1)
	for _, tc := range []struct {
		elapsed, observed int
		status            string
		votes             int
	}{
		{310, 80, evalStale, 0}, {320, 90, evalStale, 0}, {330, 330, evalHealthy, 1}, {460, 460, evalHealthy, 1}, {470, 470, evalHealthy, 0},
	} {
		(*clock)(now.Add(time.Duration(tc.elapsed) * time.Second))
		insertMetricSample(t, ctx, node.ID, rule.Kind, 0, now.Add(time.Duration(tc.observed)*time.Second))
		mustRound(t, svc, 0)
		got := latestAlert(t, ctx)
		if got.EvaluationStatus != tc.status || got.MissRounds != tc.votes || (got.State == model.AlertStateResolved) != (tc.elapsed == 470) {
			t.Fatalf("t=%d: unexpected health: %+v", tc.elapsed, got)
		}
	}
	if notify.count() != 2 {
		t.Fatalf("notices=%d", notify.count())
	}
}

func TestRuleBoundaryOnlyLastMatches(t *testing.T) {
	for _, size := range []int{499, 500, 501} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			svc, _, notify, user, p, agent, _ := setup(t)
			ctx := context.Background()
			now := svc.now()
			rules := make([]model.AlertRule, size)
			for i := range rules {
				rules[i] = model.AlertRule{Name: fmt.Sprintf("threshold-%d", i), Enabled: true, ProjectID: p.ID, Source: "metric", Kind: "cpu_usage", Threshold: 90}
			}
			rules[size-1].Threshold = 20
			if err := db.GetDB().CreateInBatches(rules, 100).Error; err != nil {
				t.Fatal(err)
			}
			insertMetricSample(t, ctx, agent.ID, "cpu_usage", 60, now)
			mustRound(t, svc, 1)
			got, err := svc.ListRulePage(ctx, user, p.ID, 1, 10)
			if err != nil || got.Coverage.Enabled != int64(size) || got.Coverage.Recent != int64(size) || got.Coverage.Failed != 0 ||
				got.Coverage.Pending != 0 || got.Coverage.NoData != 0 || latestAlert(t, ctx).RuleID != rules[size-1].ID || notify.count() != 1 {
				t.Fatalf("size=%d page=%+v err=%v", size, got, err)
			}
			t.Logf("attempted=%d enabled=%d fired only rule #%d", got.Coverage.Recent, got.Coverage.Enabled, rules[size-1].ID)
		})
	}
}

func TestPageReadsSharedWindowOnceAndIsolatesProjects(t *testing.T) {
	svc, _, notify, user, p, a, clock := setup(t)
	ctx := context.Background()
	now := svc.now()
	other := &model.Project{Name: "isolated", OwnerID: user.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, other, &model.ProjectMember{UserID: user.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	b := &model.Agent{AgentUUID: "agent-separate", ProjectID: other.ID, Hostname: "node-separate", MAC: "01:23:45:67:89:5a", IP: "10.0.0.16", Status: model.AgentStatusAllowed, AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	add := func(projectID uint64, kind string, window int, threshold float64) uint64 {
		t.Helper()
		row, err := svc.CreateRule(ctx, user, projectID, RuleInput{Name: fmt.Sprintf("rule-%d-%s-%d-%.0f", projectID, kind, window, threshold), Source: "metric", Kind: kind, DurationSec: window, Threshold: threshold})
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	add(p.ID, "cpu_usage", 120, 90)
	first := add(p.ID, "cpu_usage", 120, 20)
	add(p.ID, "cpu_usage", 120, 70)
	second := add(other.ID, "cpu_usage", 120, 20)
	add(p.ID, "cpu_usage", 60, 20)
	third := add(p.ID, "memory_usage", 60, 20)
	insertMetricSample(t, ctx, a.ID, "cpu_usage", 60, now.Add(-90*time.Second))
	insertMetricSample(t, ctx, a.ID, "cpu_usage", 10, now)
	insertMetricSample(t, ctx, a.ID, "memory_usage", 90, now)
	insertMetricSample(t, ctx, b.ID, "cpu_usage", 30, now)
	reads := 0
	store := db.GetDB()
	if err := store.Callback().Row().After("gorm:row").Register("test:count_aggregate", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "MAX(value) AS max_v") {
			reads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	mustRound(t, svc, 3)
	var rows []model.AlertInstance
	if err := store.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if reads != 4 || len(rows) != 3 || rows[0].RuleID != first || rows[0].Value != 60 || rows[1].RuleID != second || rows[1].AgentID != b.ID || rows[1].Value != 30 || rows[2].RuleID != third || rows[2].Value != 90 {
		t.Fatalf("reads=%d wrong scope: %+v", reads, rows)
	}
	(*clock)(now.Add(3 * time.Minute))
	mustRound(t, svc, 0)
	if reads != 8 || notify.count() != 3 || latestAlert(t, ctx).EvaluationStatus != evalMissing {
		t.Fatalf("cached across rounds: reads=%d", reads)
	}
}

func TestCloseRechecksDiagnosisBoundAfterInitialRead(t *testing.T) {
	svc, link, _, _, p, a, _ := setup(t)
	ctx := context.Background()
	row := &model.AlertInstance{ProjectID: p.ID, AgentID: a.ID, ResourceID: a.AgentUUID, State: "firing", Source: "metric", Kind: "cpu_usage", FiredAt: svc.now()}
	if err := svc.rules.CreateInstance(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := svc.rules.UpdateInstance(ctx, row.ID, map[string]any{"state": "diagnosing", "diagnosis_task_id": 55}); err != nil {
		t.Fatal(err)
	}
	ok, err := svc.closeWithDiagnosis(ctx, row, "user:1", "manual", map[string]any{"state": "closed", "resolution_reason": "manual", "closed_at": svc.now()})
	got := latestAlert(t, ctx)
	if _, cancels := link.calls(); !ok || err != nil || got.State != "closed" || got.DiagnosisStatus != "canceled" || cancels != 1 {
		t.Fatalf("missed concurrent diagnosis: ok=%v err=%v cancels=%d row=%+v", ok, err, cancels, got)
	}
}

func TestDutyLeaderResumesAtOldestEnabledReceipt(t *testing.T) {
	s, _, _, _, p, _, clock := setup(t)
	ctx := t.Context()
	period := 10 * time.Second
	now := s.now().Truncate(time.Second)
	(*clock)(now)
	check := func(want time.Duration) {
		t.Helper()
		got, err := s.firstEvaluationDelay(ctx, period)
		if err != nil || got != want {
			t.Fatalf("got %v err %v want %v", got, err, want)
		}
	}
	check(period)
	active := &model.AlertRule{ProjectID: p.ID, Name: "first", Enabled: true}
	noDutyError(t, s.rules.CreateRule(ctx, active))
	check(0)
	record := func(r *model.AlertRule, at time.Time) {
		t.Helper()
		noDutyError(t, s.rules.RecordEvaluation(ctx, []uint64{r.ID}, r.ConditionVersion, "evaluated", at))
	}
	record(active, now.Add(-3*time.Second))
	check(7 * time.Second)
	// A late completion from an older round cannot rewind the receipt.
	record(active, now.Add(-time.Minute))
	check(7 * time.Second)
	second := &model.AlertRule{ProjectID: p.ID, Name: "incomplete page", Enabled: true}
	noDutyError(t, s.rules.CreateRule(ctx, second))
	check(0)
	record(second, now.Add(-9*time.Second))
	check(time.Second)
	(*clock)(now.Add(12 * time.Second))
	check(0)
	(*clock)(now.Add(-time.Minute))
	check(period)
	(*clock)(now)
	noDutyError(t, s.rules.UpdateRule(ctx, second.ID, map[string]any{"enabled": false}))
	check(7 * time.Second)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := s.firstEvaluationDelay(stopped, period); err == nil || got != 0 {
		t.Errorf("query failure silently postponed evaluation: delay=%s err=%v", got, err)
	}
}
