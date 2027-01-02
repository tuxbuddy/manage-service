package job

import (
	"context"
	"errors"
	"testing"
	"time"

	alertsvc "github.com/tuxbuddy/manage-service/internal/app/alert"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type failNotifier struct{}

func (failNotifier) IngestExternal(context.Context, []alertsvc.InboundAlert) (alertsvc.IngestSummary, error) {
	return alertsvc.IngestSummary{}, errors.New("simulated unavailability")
}

func TestDailyScheduleAlertRetryAndRecovery(t *testing.T) {
	s, u, p, ids := newJobTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(24 * time.Hour)
	s.nowFn = func() time.Time { return now }
	script, err := s.CreateScript(ctx, u, p, ScriptInput{Name: "uptime", Interpreter: "sh", Content: "uptime"})
	if err != nil {
		t.Fatal(err)
	}
	book, err := s.CreatePlaybook(ctx, u, p, PlaybookInput{Name: "daily", Steps: []StepInput{{Name: "daily", StepType: "script", ScriptID: script.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	group, err := s.CreateSelector(ctx, u, p, SelectorInput{Name: "selected", Selector: TargetSelector{AgentIDs: ids[:1]}})
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	schedule, err := s.CreateSchedule(ctx, u, p, ScheduleInput{Name: "daily", Cron: "0 9 * * *", Timezone: "Asia/Shanghai", PlaybookID: book.ID, TargetSelectorID: group.ID, Notify: true, Enabled: &enabled})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.RunDueSchedules(ctx, now); err != nil || n != 0 {
		t.Fatalf("first tick %d %v", n, err)
	}
	now = now.Add(time.Hour)
	for day := range 7 {
		if n, err := s.RunDueSchedules(ctx, now); err != nil || n != 1 {
			t.Fatalf("day %d started %d %v", day, n, err)
		}
		if n, err := s.RunDueSchedules(ctx, now); err != nil || n != 0 {
			t.Fatalf("duplicate run %d %v", n, err)
		}
		rows, total, err := s.ListExecutions(ctx, u, p, "", "", 1, 10)
		if err != nil || total != int64(day+1) || rows[0].ScheduleID != schedule.ID {
			t.Fatalf("day %d rows %d %v", day, total, err)
		}
		v, err := s.GetExecution(ctx, u, p, rows[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		status := "success"
		if day == 1 {
			status = "failed"
		}
		leaseResult(t, s, v.Targets[0], status)
		if err := s.AdvanceActive(ctx); err != nil {
			t.Fatal(err)
		}
		if day == 1 {
			s.WithScheduleAlerts(failNotifier{})
			if err := s.flushAlerts(ctx, now); err == nil {
				t.Fatal("failure lost")
			}
		}
		s.WithScheduleAlerts(alertsvc.NewService())
		if err := s.flushAlerts(ctx, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := s.flushAlerts(ctx, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		alerts, count, err := dao.NewAlertRepository().ListInstances(ctx, p, "", 0, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if day == 0 {
			if count != 0 {
				t.Fatal("success alone created an alert")
			}
		} else {
			expected := model.AlertStateResolved
			if day == 1 {
				expected = model.AlertStateFiring
			}
			if count != 1 || alerts[0].State != expected || alerts[0].AgentID != 0 {
				t.Fatalf("day %d wanted %s, got %d %v", day, expected, count, alerts)
			}
		}
		now = now.Add(24 * time.Hour)
	}
}
