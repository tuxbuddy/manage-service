package alert

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func weekSeed(t *testing.T, n *model.Agent, at time.Time, state, observation string) *model.AlertInstance {
	t.Helper()
	row := &model.AlertInstance{ProjectID: n.ProjectID, AgentID: n.ID, ResourceID: n.AgentUUID, State: state,
		EvaluationStatus: observation, Kind: "io", FiredAt: at, Summary: "private-alert", EvidenceJSON: "private-evidence"}
	if state == "resolved" {
		ended := at.Add(time.Minute)
		row.ResolvedAt = &ended
	}
	noDutyError(t, db.GetDB().Create(row).Error)
	return row
}

func weekTransfer(t *testing.T, p uint64, at time.Time, action string) *model.IncidentEvent {
	t.Helper()
	row := &model.IncidentEvent{ProjectID: p, IncidentID: 66, Action: action, ActorID: 27, ActorName: "private-operator", Note: "private-handoff", CreatedAt: at}
	noDutyError(t, db.GetDB().Create(row).Error)
	return row
}

func weekEdit(kind string, id uint64, at time.Time, outcome, evidence string, version uint64) DutyReviewInput {
	return DutyReviewInput{Kind: kind, ID: id, OccurredAt: at.UTC().Format(time.RFC3339Nano), Version: &version, Outcome: outcome, FirstEvidenceUTC: &evidence}
}

func TestDutyWeekCohorts(t *testing.T) {
	s, _, _, admin, p, n, clock := setup(t)
	ctx := t.Context()
	member := dutyUser(t, p.ID, "member")
	begin := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	end := begin.AddDate(0, 0, 7)
	(*clock)(end.Add(time.Hour))
	service := dutyUser(t, 0, "other")
	other := *n
	other.ProjectID = p.ID + 1
	weekSeed(t, n, begin.Add(-time.Second), "resolved", "healthy")
	weekSeed(t, n, end, "resolved", "healthy")
	weekSeed(t, &other, begin, "resolved", "healthy")
	weekTransfer(t, p.ID, end, "handoff")
	weekTransfer(t, p.ID, begin, "assign")
	weekTransfer(t, p.ID+1, begin, "handoff")
	weekTransfer(t, p.ID, begin.Add(-time.Second), "handoff")
	rows := []*model.AlertInstance{
		weekSeed(t, n, begin, "resolved", "healthy"),
		weekSeed(t, n, begin.Add(time.Second), "resolved", "breached"),
		weekSeed(t, n, begin.Add(time.Minute), "resolved", "error"),
		weekSeed(t, n, begin.Add(2*time.Minute), "resolved", "no_data"),
		weekSeed(t, n, begin.Add(3*time.Minute), "closed", "not_evaluated"),
		weekSeed(t, n, end.Add(-time.Second), "firing", "stale"),
	}
	for i, out := range []string{"incorrect", "supported", "unclear", "not_checked", "manual", "active"} {
		a := rows[i]
		evidence := ""
		if i < 3 || i == 5 {
			d := []time.Duration{10 * time.Second, 5 * time.Second, 20 * time.Second, 0, 0, 40 * time.Second}[i]
			evidence = a.FiredAt.Add(d).Format(time.RFC3339Nano)
		}
		input := weekEdit("signal", a.ID, a.FiredAt, out, evidence, 0)
		receipt, err := s.ReviewDutyItem(ctx, admin, p.ID, input)
		noDutyError(t, err)
		if receipt.Version != 1 || receipt.ID != a.ID {
			t.Fatalf("receipt %+v", receipt)
		}
	}
	for _, out := range []string{"independent", "needs_help", "not_checked"} {
		h := weekTransfer(t, p.ID, begin, "handoff")
		if out != "not_checked" {
			_, err := s.ReviewDutyItem(ctx, admin, p.ID, weekEdit("handoff", h.ID, h.CreatedAt, out, "", 0))
			noDutyError(t, err)
		}
	}
	_, err := s.DutyWeek(ctx, service, p.ID, "2026-12-21", "signal", 0, 2)
	mustBeDenied(t, err)
	d, err := s.DutyWeek(ctx, member, p.ID, "2026-12-21", "signal", 0, 2)
	noDutyError(t, err)
	v := d.Summary
	if d.CanReview || d.ProjectID != p.ID || v.Signals != 6 || v.WithoutAttempt != 6 || v.Evidence.Valid != 4 ||
		v.Evidence.Missing != 2 || v.Evidence.MedianSeconds == nil || *v.Evidence.MedianSeconds != 15 ||
		v.Evidence.P90Seconds == nil || *v.Evidence.P90Seconds != 40 || v.Resolved != 4 || v.Reviewed != 3 ||
		v.WrongRecovery.Count != 1 || v.WrongRecovery.Denominator != 2 || *v.WrongRecovery.Fraction != .5 ||
		v.Independent.Count != 1 || v.Independent.Denominator != 2 || v.Handoffs["not_checked"] != 1 ||
		v.Conclusive.Fraction != nil || v.Conclusive.Denominator != 0 || v.Observation["no_data"] != 2 ||
		v.Observation["observed"] != 2 || v.Observation["query_error"] != 1 || v.Observation["not_evaluated"] != 1 {
		t.Fatalf("weekly report %+v", d)
	}
	if len(d.Items) != 2 || d.NextBefore != rows[4].ID || d.Items[0].ID != rows[5].ID {
		t.Fatalf("cursor %v", d.Items)
	}
	more, err := s.DutyWeek(ctx, admin, p.ID, "2026-12-21", "signal", d.NextBefore, 10)
	noDutyError(t, err)
	if !more.CanReview || len(more.Items) != 4 || more.NextBefore != 0 || more.Summary.Signals != 6 {
		t.Fatal("page changed totals")
	}
	h, err := s.DutyWeek(ctx, member, p.ID, "2026-12-21", "handoff", 0, 3)
	noDutyError(t, err)
	if len(h.Items) != 3 || h.NextBefore != 0 || h.Items[0].IncidentID != 66 || h.Items[0].Outcome != "not_checked" {
		t.Fatal(h.Items)
	}
	for _, val := range []*DutyWeekView{d, more, h} {
		b, err := json.Marshal(val)
		noDutyError(t, err)
		if strings.Contains(string(b), "private-") || strings.Contains(string(b), "reviewer_id") {
			t.Fatal("private information crossed project summary")
		}
	}
}

func TestDutyWeekAttempts(t *testing.T) {
	s, _, _, user, p, n, clock := setup(t)
	ctx := t.Context()
	begin := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	(*clock)(begin.AddDate(0, 0, 10))
	signal := weekSeed(t, n, begin, "firing", "breached")
	weekSeed(t, n, begin, "closed", "")
	base := model.VerificationTask{ProjectID: p.ID, AgentID: n.ID, ResourceID: n.AgentUUID, CaseRef: fmt.Sprintf("alert:%d", signal.ID), Status: "succeeded", AttemptID: 1}
	g := db.GetDB()
	for _, change := range []func(*model.VerificationTask){
		func(r *model.VerificationTask) { r.ProjectID++ }, func(r *model.VerificationTask) { r.AgentID++ },
		func(r *model.VerificationTask) { r.ResourceID = "other" }, func(r *model.VerificationTask) { r.CaseRef += "0" },
		func(r *model.VerificationTask) { r.CaseRef = "not-an-alert" },
	} {
		r := base
		change(&r)
		noDutyError(t, g.Create(&r).Error)
	}
	for _, state := range []string{"pending", "running", "canceled", "invalid"} {
		r := base
		r.Status = state
		noDutyError(t, g.Create(&r).Error)
	}
	task := base
	task.AttemptID = 6
	noDutyError(t, g.Create(&task).Error)
	for i, out := range []string{"inconclusive", "failed", "succeeded", "failed"} {
		snap := task
		snap.Status = out
		snap.AttemptID = i + 1
		if i == 2 {
			snap.ProjectID++
		}
		b, err := json.Marshal(snap)
		noDutyError(t, err)
		if i == 3 {
			b = []byte("malformed")
		}
		noDutyError(t, g.Create(&model.VerificationAttempt{TaskID: task.ID, AttemptID: i + 1, StartedAt: begin, SnapshotJSON: string(b)}).Error)
	}
	d, err := s.DutyWeek(ctx, user, p.ID, "2026-12-21", "signal", 0, 1)
	noDutyError(t, err)
	v := d.Summary
	// Four standalone attempts, five archives (including one absent) and the current result.
	if v.Signals != 2 || v.WithoutAttempt != 1 || v.Conclusive.Count != 2 || v.Conclusive.Denominator != 10 ||
		v.Attempts["pending"] != 2 || v.Attempts["cancelled"] != 1 || v.Attempts["error"] != 4 ||
		v.Attempts["inconclusive"] != 1 || v.Attempts["failed"] != 1 || v.Attempts["succeeded"] != 1 ||
		v.Evidence.MedianSeconds != nil || v.Evidence.P90Seconds != nil || v.WrongRecovery.Fraction != nil || v.Independent.Fraction != nil {
		t.Fatalf("attempts %+v", v)
	}
}

func TestDutyWeekPersonalReview(t *testing.T) {
	s, _, _, admin, p, n, clock := setup(t)
	ctx := t.Context()
	member := dutyUser(t, p.ID, "reader")
	outsider := dutyUser(t, 0, "outsider")
	start := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	(*clock)(start.Add(time.Hour))
	a := weekSeed(t, n, start, "resolved", "healthy")
	active := weekSeed(t, n, start, "firing", "breached")
	assignment := weekTransfer(t, p.ID, start, "assign")
	transfer := weekTransfer(t, p.ID, start, "handoff")
	in := weekEdit("signal", a.ID, start, "incorrect", "2026-12-21T00:00:04.125Z", 0)
	assertCode := func(err error, code int) {
		t.Helper()
		if apperrors.GetErrorCode(err) != code {
			t.Fatalf("wanted %d, got %v", code, err)
		}
	}
	for _, actor := range []*model.User{member, outsider, nil} {
		_, e := s.ReviewDutyItem(ctx, actor, p.ID, in)
		mustBeDenied(t, e)
	}
	sa := &model.ServiceAccount{ID: admin.ID, Name: "maintenance", Scopes: authsvc.ScopeAdmin}
	key, _ := authsvc.ServiceAccountPrincipal(sa)
	sc := authsvc.WithServiceAccount(ctx, sa)
	_, err := s.ReviewDutyItem(sc, key, p.ID, in)
	assertCode(err, apperrors.CodeForbidden)
	page, err := s.DutyWeek(sc, key, p.ID, "2026-12-21", "signal", 0, 3)
	noDutyError(t, err)
	if page.CanReview {
		t.Fatal("machine could attest personal review")
	}
	for _, bad := range []DutyReviewInput{
		{}, weekEdit("handoff", transfer.ID, start, "incorrect", "", 0),
		weekEdit("handoff", transfer.ID, start, "independent", "2026-12-21T00:00:05Z", 0),
		weekEdit("signal", a.ID, start, "independent", "", 0), weekEdit("signal", a.ID, start, "supported", "2026-12-21T00:00:03", 0),
		weekEdit("signal", a.ID, start, "supported", "2026-12-20T23:59:59Z", 0),
		weekEdit("signal", a.ID, start, "supported", "2026-12-21T01:00:01Z", 0),
		weekEdit("signal", a.ID, start, "supported", "2026-12-21T00:00:05+02:00", 0),
		weekEdit("signal", a.ID, start, "supported", "2026-12-21T00:00:00.1234567Z", 0),
	} {
		_, e := s.ReviewDutyItem(ctx, admin, p.ID, bad)
		assertCode(e, apperrors.CodeBadRequest)
	}
	for _, clear := range []func(*DutyReviewInput){
		func(v *DutyReviewInput) { v.FirstEvidenceUTC = nil }, func(v *DutyReviewInput) { v.Version = nil },
		func(v *DutyReviewInput) { v.Kind = "invalid" }, func(v *DutyReviewInput) { v.OccurredAt = "" },
		func(v *DutyReviewInput) { v.ID = 0 },
	} {
		bad := in
		clear(&bad)
		_, e := s.ReviewDutyItem(ctx, admin, p.ID, bad)
		assertCode(e, apperrors.CodeBadRequest)
	}
	_, err = s.ReviewDutyItem(ctx, admin, p.ID, weekEdit("signal", active.ID, start, "supported", "", 0))
	assertCode(err, apperrors.CodeConflict)
	_, err = s.ReviewDutyItem(ctx, admin, p.ID, weekEdit("handoff", assignment.ID, start, "independent", "", 0))
	assertCode(err, apperrors.CodeNotFound)
	_, err = s.ReviewDutyItem(ctx, admin, p.ID, weekEdit("signal", a.ID, start.Add(-time.Second), "supported", "", 0))
	assertCode(err, apperrors.CodeConflict)
	foreign := *n
	foreign.ProjectID++
	f := weekSeed(t, &foreign, start, "resolved", "healthy")
	_, err = s.ReviewDutyItem(ctx, admin, p.ID, weekEdit("signal", f.ID, start, "supported", "", 0))
	assertCode(err, apperrors.CodeNotFound)
	_, err = s.ReviewDutyItem(ctx, admin, p.ID, in)
	noDutyError(t, err)
	_, err = s.ReviewDutyItem(ctx, admin, p.ID, in)
	assertCode(err, apperrors.CodeConflict)
	page, err = s.DutyWeek(ctx, member, p.ID, "2026-12-21", "signal", 0, 10)
	noDutyError(t, err)
	if page.Summary.WrongRecovery.Count != 1 || *page.Summary.Evidence.MedianSeconds != 4.125 {
		t.Fatal(page.Summary)
	}
	corrected := weekEdit("signal", a.ID, start, "supported", "", 1)
	ack, err := s.ReviewDutyItem(ctx, admin, p.ID, corrected)
	noDutyError(t, err)
	if ack.Version != 2 {
		t.Fatal(ack)
	}
	s2 := NewService()
	s2.now = s.now
	page, err = s2.DutyWeek(ctx, member, p.ID, "2026-12-21", "signal", 0, 10)
	noDutyError(t, err)
	if page.Summary.Evidence.Valid != 0 || page.Summary.WrongRecovery.Count != 0 || page.Summary.WrongRecovery.Denominator != 1 ||
		page.Items[1].Version != 2 || page.Items[1].Outcome != "supported" {
		t.Fatalf("correction not preserved %+v", page)
	}
	var rows []model.DutyReview
	noDutyError(t, db.GetDB().Order("version").Find(&rows).Error)
	if len(rows) != 2 || rows[0].ReviewerID != admin.ID || rows[0].Outcome != "incorrect" || rows[1].Outcome != "supported" {
		t.Fatal("previous decisions must be retained", rows)
	}
}

func TestDutyWeekBeyondFirstPage(t *testing.T) {
	s, _, _, u, p, n, clock := setup(t)
	ctx := t.Context()
	start := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	(*clock)(start.Add(6 * time.Hour))
	for _, k := range []string{"", "2026-02-30", "2026-12-22", "2026-12-1", "2026-12-21T12:00:00Z", "2026-12-21 "} {
		_, err := s.DutyWeek(ctx, u, p.ID, k, "signal", 0, 50)
		mustBeDenied(t, err)
	}
	for _, k := range []int{-1, 0, 101} {
		_, err := s.DutyWeek(ctx, u, p.ID, "2026-12-21", "signal", 0, k)
		mustBeDenied(t, err)
	}
	_, err := s.DutyWeek(ctx, u, p.ID, "2026-12-21", "owner", 0, 1)
	mustBeDenied(t, err)
	batch := make([]model.AlertInstance, 1001)
	for i := range batch {
		batch[i] = model.AlertInstance{ProjectID: p.ID, AgentID: n.ID, ResourceID: n.AgentUUID,
			FiredAt: start.Add(time.Duration(i) * time.Second), State: "firing", EvaluationStatus: "insufficient"}
	}
	g := db.GetDB()
	noDutyError(t, g.CreateInBatches(&batch, 30).Error)
	row := &batch[0]
	_, err = s.ReviewDutyItem(ctx, u, p.ID, weekEdit("signal", row.ID, row.FiredAt, "active", "2026-12-21T00:00:00Z", 0))
	noDutyError(t, err)
	var cursor uint64
	seen := map[uint64]bool{}
	for page := 0; page < 11; page++ {
		d, e := s.DutyWeek(ctx, u, p.ID, "2026-12-21", "signal", cursor, 100)
		noDutyError(t, e)
		if d.Summary.Signals != 1001 || d.Summary.Observation["no_data"] != 1001 || d.Summary.Evidence.Valid != 1 ||
			*d.Summary.Evidence.P90Seconds != 0 || (d.NextBefore == 0) != (page == 10) {
			t.Fatalf("week total or pagination %+v", d.Summary)
		}
		for _, item := range d.Items {
			if seen[item.ID] {
				t.Fatal("duplicate item", item.ID)
			}
			seen[item.ID] = true
		}
		cursor = d.NextBefore
	}
	if len(seen) != 1001 {
		t.Fatal("lost items", len(seen))
	}
}

func TestDutyWeekTwoReviewers(t *testing.T) {
	s, _, _, admin, p, n, _ := setupWithDB(t, t.TempDir()+"/test.db")
	member := dutyUser(t, p.ID, "co-reviewer")
	g := db.GetDB()
	noDutyError(t, g.Model(&model.ProjectMember{}).Where("project_id = ? AND user_id = ?", p.ID, member.ID).
		Update("role", model.ProjectRoleAdmin).Error)
	input := weekSeed(t, n, s.now().Add(-time.Minute), "resolved", "healthy")
	edits := []DutyReviewInput{
		weekEdit("signal", input.ID, input.FiredAt, "incorrect", "", 0),
		weekEdit("signal", input.ID, input.FiredAt, "supported", "", 0),
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	for i, actor := range []*model.User{admin, member} {
		go func() { <-start; _, err := s.ReviewDutyItem(t.Context(), actor, p.ID, edits[i]); done <- err }()
	}
	close(start)
	success, conflicts := 0, 0
	for range 2 {
		if err := <-done; err == nil {
			success++
		} else if apperrors.GetErrorCode(err) == apperrors.CodeConflict {
			conflicts++
		} else {
			t.Error(err)
		}
	}
	var total int64
	noDutyError(t, g.Model(&model.DutyReview{}).Count(&total).Error)
	if success != 1 || conflicts != 1 || total != 1 {
		t.Fatalf("one accepted decision: %d %d %d", success, conflicts, total)
	}
}

func TestDutyWeekSilentWrite(t *testing.T) {
	s, _, _, u, p, n, _ := setup(t)
	input := weekSeed(t, n, s.now().Add(-time.Minute), "resolved", "healthy")
	g := db.GetDB()
	noDutyError(t, g.Exec("CREATE TRIGGER no_attestation BEFORE INSERT ON duty_reviews BEGIN SELECT RAISE(IGNORE); END").Error)
	c := weekEdit("signal", input.ID, input.FiredAt, "supported", "", 0)
	if v, err := s.ReviewDutyItem(t.Context(), u, p.ID, c); err == nil || v != nil {
		t.Fatal("confirmed ignored write")
	}
	var count int64
	noDutyError(t, g.Model(&model.DutyReview{}).Count(&count).Error)
	if count != 0 {
		t.Fatal("failed review produced a row")
	}
	noDutyError(t, g.Exec("DROP TRIGGER no_attestation").Error)
	_, err := s.ReviewDutyItem(t.Context(), u, p.ID, c)
	noDutyError(t, err)
}
