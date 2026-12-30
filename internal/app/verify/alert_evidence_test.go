package verify

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Run each comparison against the real metric reader and SQLite. Both halves
// must contain the selected target. A row from a different object cannot help.
func TestAlertEvidenceReplay(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		after      int
	}{
		{"repeat", "failed", 2},
		{"replacement", "inconclusive", 0},
		{"transferred", "inconclusive", 0},
		{"departmentOnly", "succeeded", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, admin, node, clock := newVerifyEnv(t, nil)
			svc.plane = NewDefaultPlane()
			clock.t = clock.Now().Truncate(time.Second)
			anchor := clock.Now()
			alert := &model.AlertInstance{
				ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID,
				Source: "metric", Kind: throttleMetric,
				TargetLabel: "container_id", TargetValue: "A", State: "firing", FiredAt: anchor,
			}
			if err := dao.NewAlertRepository().CreateInstance(ctx, alert); err != nil {
				t.Fatal(err)
			}
			input := containerInput(node.ID, "A")
			input.CaseRef = fmt.Sprintf("alert:%d", alert.ID)
			view, err := svc.Create(ctx, admin, node.ProjectID, input)
			if err != nil {
				t.Fatal(err)
			}
			id := view.ID
			if got, err := svc.tasks.LatestForAlert(ctx, alert); err != nil || got != id {
				t.Fatalf("detail linked to %d, want %d: %v", got, id, err)
			}
			add := func(seconds int, tags string, v float64) {
				t.Helper()
				sample := &model.MetricSample{AgentID: node.ID, Metric: throttleMetric, TS: anchor.Add(time.Duration(seconds) * time.Second), Tags: tags, Value: v}
				if err := dao.NewMetricRepository().Insert(ctx, []*model.MetricSample{sample}); err != nil {
					t.Fatal(err)
				}
			}
			step := func() {
				t.Helper()
				if err := svc.StepOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			const target = "container_id=A,name=worker"
			add(-110, target, 60)
			add(-30, target, 60)
			step()
			// An old point arriving after baseline collection must never rewrite it.
			add(-20, target, 10)
			switch tc.name {
			case "repeat":
				add(65, target, 60)
				add(150, target, 45)
				// Weighting the second point five times turns a 12.5% drop into
				// a 20.83% drop, incorrectly crossing the 20% success threshold.
				for range 2 {
					add(150, "name=worker,container_id=A", 45)
					add(150, target, 45)
				}
			case "replacement":
				add(65, "container_id=B,name=worker", 0)
				add(150, "container_id=B,name=worker", 0)
			case "transferred", "departmentOnly":
				changes := map[string]any{"department": "other"}
				if tc.name == "transferred" {
					changes["project_id"] = node.ProjectID + 1
				}
				if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", node.ID).Updates(changes).Error; err != nil {
					t.Fatal(err)
				}
				add(65, target, 30)
				add(150, target, 30)
			}
			clock.Advance(195 * time.Second)
			step()
			result, err := svc.Get(ctx, admin, id)
			if err != nil || result.Evidence == nil || len(result.Evidence.Metrics) != 1 {
				t.Fatalf("missing evidence: %+v %v", result, err)
			}
			m := result.Evidence.Metrics[0]
			if result.Status != tc.want || m.Before.Count != 2 || m.Before.Avg != 60 || m.After.Count != tc.after || (tc.name == "repeat" && m.After.Avg != 52.5) {
				t.Fatalf("verdict=%s before=%.2f (%d) after=%.2f (%d)", result.Status, m.Before.Avg, m.Before.Count, m.After.Avg, m.After.Count)
			}
			add(165, target, 0)
			step()
			again, err := svc.Get(ctx, admin, id)
			if err != nil || again.Status != result.Status || !reflect.DeepEqual(result.Evidence, again.Evidence) {
				t.Fatalf("late reading rewrote verdict: %+v %v", again, err)
			}
			if tc.name == "transferred" {
				if retry, err := svc.RetryAttempt(ctx, admin, id, 1, ""); err == nil || retry != nil {
					t.Fatalf("retried after project transfer: %+v %v", retry, err)
				}
			}
			if tc.name == "repeat" {
				checkAlertRetryHistory(t, svc, admin, alert.ID, result)
			}
		})
	}
}

// Advice must never take over the alert reference or the verification attempt.
func checkAlertRetryHistory(t *testing.T, svc *Service, admin *model.User, alertID uint64, original *View) {
	t.Helper()
	ctx := context.Background()
	ref := fmt.Sprintf("alert:%d", alertID)
	retry, err := svc.RetryAttempt(ctx, admin, original.ID, 1, "再次人工核对")
	if err != nil || retry.CaseRef != ref || retry.AttemptID != 2 || retry.Evidence != nil {
		t.Fatalf("wrong retry: %+v %v", retry, err)
	}
	if dup, err := svc.RetryAttempt(ctx, admin, original.ID, 1, ""); err == nil || dup != nil {
		t.Fatalf("accepted stale retry: %+v %v", dup, err)
	}
	rows, count, err := svc.History(ctx, admin, alertID, 1, 10)
	if err != nil || count != 2 || len(rows) != 2 {
		t.Fatalf("want exactly two attempts, got %d: %v", count, err)
	}
	seen := map[int]bool{}
	for _, row := range rows {
		if seen[row.AttemptID] || row.CaseRef != ref || row.ID != original.ID {
			t.Fatalf("wrong alert or duplicate attempt: %+v", row)
		}
		seen[row.AttemptID] = true
		switch row.AttemptID {
		case 1:
			if !row.Archived || row.Status != original.Status || row.EvidenceID != original.EvidenceID ||
				!reflect.DeepEqual(row.Evidence, original.Evidence) {
				t.Fatalf("lost original evidence: %+v", row)
			}
		case 2:
			if row.Archived || row.Evidence != nil || row.EvidenceID != "" {
				t.Fatalf("retry inherited evidence: %+v", row)
			}
		default:
			t.Fatalf("unexpected attempt %d", row.AttemptID)
		}
	}
}

func TestRevokedMemberCannotReadOrRetry(t *testing.T) {
	ctx := context.Background()
	svc, admin, node, clock := newVerifyEnv(t, nil)
	svc.plane = NewDefaultPlane()
	repo := dao.NewProjectRepository()
	user := &model.User{ID: 42, Username: "member"}
	if err := repo.AddMember(ctx, &model.ProjectMember{UserID: user.ID, ProjectID: node.ProjectID, Role: model.ProjectRoleMember}); err != nil {
		t.Fatal(err)
	}
	v, err := svc.Create(ctx, admin, node.ProjectID, containerInput(node.ID, "A"))
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Get(ctx, user, v.ID)
	if err != nil || got.Status != "inconclusive" || got.Evidence == nil || got.AttemptID != 1 {
		t.Fatalf("first attempt: %+v %v", got, err)
	}
	if n, err := repo.RemoveMember(ctx, node.ProjectID, user.ID); err != nil || n != 1 {
		t.Fatalf("revocation: %d %v", n, err)
	}
	if got, err := svc.Get(ctx, user, v.ID); err == nil || got != nil {
		t.Fatalf("revoked detail: %+v %v", got, err)
	}
	if got, err := svc.Retry(ctx, user, v.ID); err == nil || got != nil {
		t.Fatalf("revoked retry: %+v %v", got, err)
	}
	if rows, n, err := svc.List(ctx, user, 0, "", 1, 50); err != nil || len(rows) > 0 || n != 0 {
		t.Fatalf("revoked list: %+v %d %v", rows, n, err)
	}
	retry, err := svc.Retry(ctx, admin, v.ID)
	if err != nil || retry.Status != "pending" || retry.AttemptID != 2 ||
		retry.BaselineAt != nil || retry.VerifyAt != nil ||
		retry.Evidence != nil || retry.EvidenceID != "" || retry.FinishedAt != nil {
		t.Fatalf("retry inherited evidence: %+v %v", retry, err)
	}
	clock.Advance(time.Minute)
	if ok, err := svc.tasks.MarkRunning(ctx, v.ID, 1, "{}", clock.Now(), clock.Now()); ok || err != nil {
		t.Fatalf("accepted late baseline: %v %v", ok, err)
	}
}

func TestRepeatedMetricKeepsDistinctObservations(t *testing.T) {
	ctx := context.Background()
	_, _, node, clock := newVerifyEnv(t, nil)
	at := clock.Now().Truncate(time.Second)
	var rows []*model.MetricSample
	for _, point := range []struct {
		offset time.Duration
		tags   string
		value  float64
	}{
		{0, "a=1,b=2", 10},
		{0, "a=1,b=2", 20},
		{0, "a=1,b=3", 10},
		{0, "b=2,a=1", 10},
		{time.Second, "a=1,b=2", 10},
	} {
		rows = append(rows, &model.MetricSample{AgentID: node.ID, Metric: "cpu_usage", Tags: point.tags, Value: point.value, TS: at.Add(point.offset)})
	}
	if err := dao.NewMetricRepository().Insert(ctx, rows); err != nil {
		t.Fatal(err)
	}
	summary, ok, err := NewDefaultPlane().Aggregate(ctx, node.ProjectID, node.ID, Selector{Source: "metric", Name: "cpu_usage", Agg: "avg"}, at, at.Add(time.Minute))
	if err != nil || !ok || summary.Count != 4 || summary.Avg != 12.5 {
		t.Fatalf("distinct samples lost or repeated: %+v, %v", summary, err)
	}
}

func TestStandaloneDiagnosisMustMatchEvidenceTarget(t *testing.T) {
	ctx := context.Background()
	svc, user, node, _ := newVerifyEnv(t, nil)
	for _, tc := range []struct {
		name           string
		project, agent uint64
		resource       string
	}{
		{"other project", node.ProjectID + 1, node.ID, node.AgentUUID},
		{"different agent", node.ProjectID, node.ID + 1, node.AgentUUID},
		{"resource replaced", node.ProjectID, node.ID, "previous-uuid"},
		{"unknown resource", node.ProjectID, node.ID, ""},
	} {
		task := &model.DiagnosisTask{
			ProjectID: tc.project, AgentID: tc.agent, ResourceID: tc.resource,
			Template:   model.DiagnosisTemplateSchedOffCPU,
			Status:     model.DiagnosisTaskSucceeded,
			ParamsJSON: "{}",
		}
		if err := dao.NewDiagnosisRepository().Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		in := containerInput(node.ID, "A")
		in.CaseRef = "INC-42"
		in.DiagnosisTaskID = task.ID
		if got, err := svc.Create(ctx, user, node.ProjectID, in); err == nil || got != nil {
			t.Fatalf("accepted %s: %+v %v", tc.name, got, err)
		}
	}
}
