package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type lateFixture struct {
	s     *Service
	user  *model.User
	v     *View
	start time.Time
	alert uint64
}

func lateVerification(t *testing.T) lateFixture {
	t.Helper()
	ctx := context.Background()
	s, user, node, clock := newVerifyEnv(t, nil)
	s.plane = NewDefaultPlane()
	clock.t = clock.t.Truncate(time.Second).Add(424357 * time.Microsecond)
	a := &model.AlertInstance{RuleID: 1, ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID, Kind: throttleMetric, Source: "metric", TargetLabel: "container_id", TargetValue: "A", State: "firing", FiredAt: clock.Now()}
	if err := dao.NewAlertRepository().CreateInstance(ctx, a); err != nil {
		t.Fatal(err)
	}
	in := containerInput(node.ID, "A")
	in.CaseRef = fmt.Sprintf("alert:%d", a.ID)
	in.BaselineWindowSec, in.VerifyWindowSec, in.VerifyAfterSec = 60, 60, 2
	v, err := s.Create(ctx, user, node.ProjectID, in)
	if err != nil {
		t.Fatal(err)
	}
	f := lateFixture{s, user, v, clock.Now().Truncate(time.Second), a.ID}
	f.add(t, -55, "A", 60)
	f.add(t, -24, "A", 60)
	f.add(t, 53, "AA", 0)
	f.add(t, 2, "A", 99)
	f.add(t, 63, "A", 99)
	if err = s.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	clock.Advance(65 * time.Second)
	if err = s.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	f.v, err = s.Get(ctx, user, v.ID)
	if err != nil || f.v.Status != "inconclusive" || f.v.Evidence == nil || f.v.Evidence.Metrics[0].After.Count != 0 {
		t.Fatalf("unexpected original evidence %v: %+v", err, f.v)
	}
	return f
}
func (f lateFixture) add(t *testing.T, sec int, id string, value float64) {
	t.Helper()
	if err := dao.NewMetricRepository().Insert(context.Background(), []*model.MetricSample{{AgentID: f.v.AgentID, Metric: throttleMetric, Tags: "container_id=" + id, Value: value, TS: f.start.Add(time.Duration(sec) * time.Second)}}); err != nil {
		t.Fatal(err)
	}
}
func (f lateFixture) read(t *testing.T) *SampleComparison {
	t.Helper()
	r, err := f.s.CompareSamples(context.Background(), f.user, f.v.ProjectID, f.v.ID, f.v.AttemptID, f.v.EvidenceID)
	if err != nil || r == nil || len(r.Metrics) != 1 || r.TaskID != f.v.ID || r.ProjectID != f.v.ProjectID || r.AttemptID != 1 || r.EvidenceID != f.v.EvidenceID || r.CheckedAt.IsZero() {
		t.Fatalf("comparison=%+v err=%v", r, err)
	}
	return r
}

func TestCompareSamplesLatePointAndRetentionDoNotRewriteVerdict(t *testing.T) {
	ctx := context.Background()
	f := lateVerification(t)
	before, err := f.s.tasks.GetByID(ctx, f.v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := f.read(t); r.Changed || r.Archived || r.Metrics[0].Before.Current.Count != 2 || r.Metrics[0].After.Current.Count != 0 {
		t.Fatalf("unchanged=%+v", r)
	}
	f.add(t, 53, "A", 60)
	f.add(t, 53, "A", 60)
	r := f.read(t)
	m := r.Metrics[0]
	if !r.Changed || m.Selector != f.v.Selectors[0].Key() || m.Before.Changed || !m.After.Changed || m.After.Saved.Count != 0 || m.After.Current.Count != 1 || m.After.Current.Avg != 60 || !m.After.Current.Incomplete {
		t.Fatalf("late, partial point not distinguished: %+v", r)
	}
	f.add(t, 3, "A", 10)
	f.add(t, 62, "A", 20)
	m = f.read(t).Metrics[0]
	if m.After.Current.Count != 3 || m.After.Current.Incomplete || m.After.Current.Avg != 30 {
		t.Fatalf("fractional bounds: %+v", m)
	}
	if err = db.GetDB().Where("agent_id = ?", f.v.AgentID).Delete(&model.MetricSample{}).Error; err != nil {
		t.Fatal(err)
	}
	m = f.read(t).Metrics[0]
	if !m.Before.Changed || m.Before.Saved.Count != 2 || m.Before.Current.Count != 0 || m.After.Changed {
		t.Fatalf("retention=%+v", m)
	}
	after, err := f.s.tasks.GetByID(ctx, f.v.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("mutated record: %v", err)
	}
}

func TestCompareSamplesLateBaselineWithSameMean(t *testing.T) {
	f := lateVerification(t)
	// An equal-valued final sample shifts the last observation without
	// changing the average, direction or coverage.
	f.add(t, -1, "A", 60)
	first := f.read(t)
	diff := first.Metrics[0].Before
	if !first.Changed || !diff.Changed || first.Metrics[0].After.Changed ||
		diff.Saved.Count != 2 || diff.Current.Count != 3 || diff.Saved.Avg != 60 || diff.Current.Avg != 60 ||
		diff.Saved.LastUnix >= diff.Current.LastUnix || len(diff.Fields) != 2 || diff.Fields[0] != "count" || diff.Fields[1] != "last_unix" {
		t.Fatalf("lost same-mean late baseline: %+v", first)
	}
	again := f.read(t)
	if again.Metrics[0].Before.Saved != diff.Saved || again.Metrics[0].Before.Current != diff.Current {
		t.Fatal("comparing samples mutated the original evidence")
	}
}

func TestCompareSamplesArchivedAttemptRequiresOriginalEvidenceAndTarget(t *testing.T) {
	ctx := context.Background()
	f := lateVerification(t)
	v := f.v
	if _, err := f.s.Retry(ctx, f.user, v.ID); err != nil {
		t.Fatal(err)
	}
	f.add(t, 53, "A", 60)
	r := f.read(t)
	if !r.Archived || !r.Changed || r.Metrics[0].After.Current.Count != 1 {
		t.Fatalf("wrong attempt: %+v", r)
	}
	var a model.VerificationAttempt
	if err := db.GetDB().First(&a, "task_id = ? AND attempt_id = ?", v.ID, 1).Error; err != nil {
		t.Fatal(err)
	}
	called := 0
	f.s.plane = FuncPlane(func(context.Context, uint64, uint64, Selector, time.Time, time.Time) (Summary, bool, error) {
		called++
		return Summary{}, false, nil
	})
	for name, corrupt := range map[string]func(*View){
		"project":   func(x *View) { x.ProjectID++ },
		"task":      func(x *View) { x.ID++ },
		"attempt":   func(x *View) { x.AttemptID++ },
		"diagnosis": func(x *View) { x.DiagnosisTaskID++ },
		"alert":     func(x *View) { x.CaseRef = "alert:42" },
		"agent":     func(x *View) { x.AgentID++ },
		"resource":  func(x *View) { x.ResourceID += "x" },
		"selector":  func(x *View) { x.Selectors[0].TargetValue = "B" },
		"criteria":  func(x *View) { x.Thresholds[0].MinPct = 5 },
		"evidence":  func(x *View) { x.Evidence.EvidenceID = "other" },
		"metric":    func(x *View) { x.Evidence.Metrics[0].TargetValue = "B" },
		"window":    func(x *View) { x.Evidence.VerifyWindow.To = x.Evidence.VerifyWindow.To.Add(time.Second) },
		"status":    func(x *View) { x.Status = "running" },
		"empty":     func(x *View) { x.Evidence = nil },
	} {
		t.Run(name, func(t *testing.T) {
			var tmp View
			if err := json.Unmarshal([]byte(a.SnapshotJSON), &tmp); err != nil {
				t.Fatal(err)
			}
			corrupt(&tmp)
			if err := db.GetDB().Model(&model.VerificationAttempt{}).Where("task_id = ? AND attempt_id = ?", v.ID, 1).Update("snapshot_json", marshalJSON(tmp)).Error; err != nil {
				t.Fatal(err)
			}
			if result, err := f.s.CompareSamples(ctx, f.user, v.ProjectID, v.ID, 1, v.EvidenceID); err == nil || result != nil || called != 0 {
				t.Fatalf("read mismatched snapshot %v %v calls=%d", result, err, called)
			}
		})
	}
}

func TestCompareSamplesChecksPermissionsBeforeAndAfterRead(t *testing.T) {
	ctx := context.Background()
	f := lateVerification(t)
	v := f.v
	u := &model.User{ID: 33, Username: "handoff"}
	target := func(user *model.User, projectID uint64, attempt int, evidence string) {
		t.Helper()
		if r, err := f.s.CompareSamples(ctx, user, projectID, v.ID, attempt, evidence); err == nil || r != nil {
			t.Fatalf("expected refusal: %+v %v", r, err)
		}
	}
	called := 0
	f.s.plane = FuncPlane(func(context.Context, uint64, uint64, Selector, time.Time, time.Time) (Summary, bool, error) {
		called++
		return Summary{}, false, nil
	})
	target(nil, v.ProjectID, 1, v.EvidenceID)
	target(u, v.ProjectID, 1, v.EvidenceID)
	target(f.user, v.ProjectID+1, 1, v.EvidenceID)
	target(f.user, v.ProjectID, 0, v.EvidenceID)
	target(f.user, v.ProjectID, 2, v.EvidenceID)
	target(f.user, v.ProjectID, 1, "other")
	target(f.user, v.ProjectID, 1, "")
	if called != 0 {
		t.Fatalf("%d unauthorized reads", called)
	}
	member := &model.ProjectMember{ProjectID: v.ProjectID, UserID: u.ID, Role: "member"}
	if err := db.GetDB().Create(member).Error; err != nil {
		t.Fatal(err)
	}
	f.s.plane = FuncPlane(func(context.Context, uint64, uint64, Selector, time.Time, time.Time) (Summary, bool, error) {
		if called == 0 {
			if err := db.GetDB().Where("project_id = ? AND user_id = ?", v.ProjectID, u.ID).Delete(&model.ProjectMember{}).Error; err != nil {
				t.Fatal(err)
			}
		}
		called++
		return Summary{Avg: 4, Count: 2}, true, nil
	})
	target(u, v.ProjectID, 1, v.EvidenceID)
	if called == 0 {
		t.Fatal("did not exercise mid-read permission change")
	}
	f.s.plane = FuncPlane(func(context.Context, uint64, uint64, Selector, time.Time, time.Time) (Summary, bool, error) {
		return Summary{}, false, errors.New("unavailable")
	})
	target(f.user, v.ProjectID, 1, v.EvidenceID)
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", v.AgentID).Update("agent_uuid", "another").Error; err != nil {
		t.Fatal(err)
	}
	f.s.plane = NewDefaultPlane()
	target(f.user, v.ProjectID, 1, v.EvidenceID)
}

func TestCompareSamplesRecognizesChangedDistributionAtSameCount(t *testing.T) {
	a := Summary{Count: 4, Avg: 2, P50: 2, P95: 3}
	b := a
	b.P95 = 4
	d := sampleDifference(a, b)
	if !d.Changed || !reflect.DeepEqual(d.Fields, []string{"p95"}) {
		t.Fatalf("delta %+v", d)
	}
}
