package alert

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestDutyWeekRetention(t *testing.T) {
	s, _, _, u, p, n, clock := setup(t)
	g, ctx := db.GetDB(), t.Context()
	begin := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	(*clock)(begin.AddDate(0, 0, 15))
	withAlertConf(t, conf.AlertConfig{RetentionDays: 10})
	cutoff := s.now().AddDate(0, 0, -10)
	// Only the first terminal signal qualifies. Open incidents, open signals
	// and a terminal signal exactly on the cutoff must survive.
	expired := weekSeed(t, n, begin, "resolved", "healthy")
	active := weekSeed(t, n, begin, "firing", "breached")
	kept := weekSeed(t, n, begin, "resolved", "healthy")
	edge := weekSeed(t, n, begin, "failed", "error")
	noDutyError(t, g.Model(&model.AlertInstance{}).Where("id IN ?", []uint64{expired.ID, active.ID, kept.ID}).Update("created_at", begin).Error)
	noDutyError(t, g.Model(kept).Update("incident_id", 987654).Error)
	noDutyError(t, g.Model(edge).Update("created_at", cutoff).Error)
	transfer := weekTransfer(t, p.ID, begin, "handoff")
	for _, v := range []DutyReviewInput{
		weekEdit("signal", expired.ID, begin, "supported", "", 0),
		weekEdit("signal", expired.ID, begin, "incorrect", "", 1),
		weekEdit("signal", active.ID, begin, "active", "2026-12-21T00:00:02Z", 0),
		weekEdit("signal", kept.ID, begin, "supported", "", 0),
		weekEdit("handoff", transfer.ID, begin, "needs_help", "", 0),
	} {
		_, err := s.ReviewDutyItem(ctx, u, p.ID, v)
		noDutyError(t, err)
	}
	count := func(table string) int64 {
		var n int64
		noDutyError(t, g.Table(table).Count(&n).Error)
		return n
	}
	noDutyError(t, g.Exec("CREATE TRIGGER keep_review BEFORE DELETE ON duty_reviews BEGIN SELECT RAISE(IGNORE); END").Error)
	if removed, err := s.rules.DeleteInstancesBefore(ctx, cutoff); err == nil || removed != 0 || count("alert_instances") != 4 || count("duty_reviews") != 5 {
		t.Fatalf("partial cleanup must roll back: removed %d err %v", removed, err)
	}
	noDutyError(t, g.Exec("DROP TRIGGER keep_review").Error)
	removed, err := s.rules.DeleteInstancesBefore(ctx, cutoff)
	noDutyError(t, err)
	if removed != 1 || count("alert_instances") != 3 || count("duty_reviews") != 3 {
		t.Fatalf("removed=%d alerts=%d reviews=%d", removed, count("alert_instances"), count("duty_reviews"))
	}
	report := func(start string, days int, partial bool) {
		t.Helper()
		conf.GlobalConfig.Alert.RetentionDays = days
		v, err := s.DutyWeek(ctx, u, p.ID, start, "signal", 0, 5)
		noDutyError(t, err)
		if start == "2026-12-21" && (v.Summary.Signals != 3 || v.Summary.Handoffs["needs_help"] != 1 || v.Summary.Evidence.Valid != 1 ||
			v.Summary.Recovery["supported"] != 1 || v.Summary.Recovery["incorrect"] != 0) {
			t.Fatal("wrong retained cohort", v.Summary)
		}
		if v.RetentionDays != max(0, days) || v.MayBeIncomplete != partial {
			t.Fatalf("unmarked coverage start=%s days=%d partial=%v", start, days, partial)
		}
	}
	report("2026-12-21", 10, true)
	report("2026-12-28", 10, false)
	report("2026-12-28", 2, true)
	// Lengthening or disabling cleanup cannot make a deleted cohort whole.
	report("2026-12-21", 90, true)
	report("2026-12-21", 0, true)
	report("2026-12-28", -1, false)
	again, err := s.rules.DeleteInstancesBefore(ctx, cutoff)
	noDutyError(t, err)
	if again != 0 {
		t.Fatal("repeat cleanup", again)
	}
}
