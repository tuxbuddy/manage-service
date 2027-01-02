package patch

import (
	"bytes"
	"encoding/csv"
	"strings"
	"testing"
	"time"

	alertsvc "github.com/tuxbuddy/manage-service/internal/app/alert"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestAssessmentReportRiskAndNotification(t *testing.T) {
	s, u, p, agents := newPatchTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Minute)
	s.nowFn = func() time.Time { return now }
	if err := db.GetDB().Model(&model.Agent{}).Where("id=?", agents[0]).Updates(map[string]any{"hostname": " =1+1", "maintainer": "fleet"}).Error; err != nil {
		t.Fatal(err)
	}
	risk, err := s.RiskSummary(ctx, u, p)
	if err != nil {
		t.Fatal(err)
	}
	if risk.OpenTotal != 3 || risk.FixableTotal != 2 || risk.SeverityCounts["CRITICAL"] != 1 || len(risk.Owners) != 1 || risk.Owners[0].Owner != "fleet" || risk.Owners[0].Open != 3 {
		t.Fatalf("unexpected risk %v %#v %v", err, risk, risk.Owners)
	}
	b, err := s.CreateBaseline(ctx, u, p, BaselineInput{Name: "daily", Rules: BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatal(err)
	}
	s.WithAssessmentAlerts(alertsvc.NewService())
	sched, err := s.ScheduleAssessment(ctx, u, p, b.ID, "* * * * *", "UTC", true)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Assess(ctx, u, p, b.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.ExportReport(ctx, u, p, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil || len(rows) < 3 || !strings.Contains(string(data), "' =1+1") || !strings.Contains(string(data), "openssl,3.0.1,3.0.2-1.oc9,missing,OSV-1") {
		t.Fatalf("report %s: %v", data, err)
	}
	if _, err := s.ExportReport(ctx, u, p+99, run.ID); err == nil {
		t.Fatal("exported report outside its project")
	}
	for _, value := range []string{"=A2", "+cmd", " \t-3", "@test", "\ttext", "\rtext"} {
		if !strings.HasPrefix(csvValue(value), "'") {
			t.Fatalf("unescaped formula %q", value)
		}
	}
	check := func(want string) {
		t.Helper()
		if err := s.notify(ctx, sched, run, nil); err != nil {
			t.Fatal(err)
		}
		list, total, err := dao.NewAlertRepository().ListInstances(ctx, p, "", 0, 10, 0)
		if err != nil || total != 1 || list[0].State != want || list[0].AgentID != 0 {
			t.Fatalf("alert %s total=%d rows=%v err=%v", want, total, list, err)
		}
	}
	check(model.AlertStateFiring)
	check(model.AlertStateFiring)
	run.AgentsNonCompliant = 0
	run.AgentsFailed = 1
	check(model.AlertStateFiring)
	run.AgentsFailed = 0
	check(model.AlertStateResolved)
}
