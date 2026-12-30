package alert

import (
	"context"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type DutyShare struct {
	Count       int      `json:"count"`
	Denominator int      `json:"denominator"`
	Fraction    *float64 `json:"fraction" openapi:"nullable"`
}

type DutyEvidenceTiming struct {
	Valid         int      `json:"valid"`
	Missing       int      `json:"missing"`
	MedianSeconds *float64 `json:"median_seconds" openapi:"nullable"`
	P90Seconds    *float64 `json:"p90_seconds" openapi:"nullable"`
}

type DutyWeekSummary struct {
	Signals        int                `json:"signals"`
	Observation    map[string]int     `json:"observation"`
	WithoutAttempt int                `json:"without_attempt"`
	Evidence       DutyEvidenceTiming `json:"evidence"`
	Recovery       map[string]int     `json:"recovery"`
	Resolved       int                `json:"resolved"`
	Reviewed       int                `json:"reviewed"`
	WrongRecovery  DutyShare          `json:"wrong_recovery"`
	Attempts       map[string]int     `json:"attempts"`
	Conclusive     DutyShare          `json:"conclusive"`
	Handoffs       map[string]int     `json:"handoffs"`
	Independent    DutyShare          `json:"independent"`
}

type DutyWeekRow struct {
	Kind             string         `json:"kind"`
	ID               uint64         `json:"id"`
	IncidentID       uint64         `json:"incident_id,omitempty"`
	OccurredAt       string         `json:"occurred_at"`
	Observation      string         `json:"observation,omitempty"`
	Outcome          string         `json:"outcome"`
	FirstEvidenceUTC string         `json:"first_evidence_utc,omitempty"`
	Attempts         map[string]int `json:"attempts,omitempty"`
	Version          uint64         `json:"version"`
}

type DutyWeekView struct {
	RetentionDays   int             `json:"retention_days"`
	MayBeIncomplete bool            `json:"may_be_incomplete"`
	ProjectID       uint64          `json:"project_id"`
	WeekStart       string          `json:"week_start"`
	EndExclusive    string          `json:"end_exclusive"`
	CalculatedAt    time.Time       `json:"calculated_at"`
	CanReview       bool            `json:"can_review"`
	Kind            string          `json:"kind"`
	Summary         DutyWeekSummary `json:"summary"`
	Items           []DutyWeekRow   `json:"items"`
	NextBefore      uint64          `json:"next_before"`
}

// The caller must specify both an expected version and a deliberate evidence
// value for a signal. An empty evidence string removes an earlier observation.
type DutyReviewInput struct {
	Kind             string  `json:"kind"`
	ID               uint64  `json:"id"`
	OccurredAt       string  `json:"occurred_at"`
	Version          *uint64 `json:"version"`
	Outcome          string  `json:"outcome"`
	FirstEvidenceUTC *string `json:"first_evidence_utc,omitempty"`
}
type DutyReviewReceipt struct {
	Kind    string `json:"kind"`
	ID      uint64 `json:"id"`
	Version uint64 `json:"version"`
}

func dutyShare(count, total int) DutyShare {
	v := DutyShare{Count: count, Denominator: total}
	if total > 0 {
		f := math.RoundToEven(1e6*float64(count)/float64(total)) / 1e6
		v.Fraction = &f
	}
	return v
}

func dutyCounts(names string) map[string]int {
	counts := make(map[string]int)
	for _, k := range strings.Fields(names) {
		counts[k] = 0
	}
	return counts
}

func dutyAttemptCounts() map[string]int {
	return dutyCounts("succeeded failed inconclusive pending cancelled error")
}

func newDutyWeekSummary() DutyWeekSummary {
	return DutyWeekSummary{
		Observation: dutyCounts("observed no_data query_error not_evaluated"),
		Recovery:    dutyCounts("active manual not_checked unclear supported incorrect"),
		Handoffs:    dutyCounts("not_checked independent needs_help"),
		Attempts:    dutyAttemptCounts(),
	}
}

func (s *DutyWeekSummary) finish(times []float64) {
	a := s.Attempts
	total := 0
	for _, v := range a {
		total += v
	}
	s.Conclusive = dutyShare(a["succeeded"]+a["failed"], total)
	r := s.Recovery
	assessed := r["incorrect"] + r["supported"]
	s.Reviewed = assessed + r["unclear"]
	s.Resolved = s.Reviewed + r["not_checked"]
	s.WrongRecovery = dutyShare(r["incorrect"], assessed)
	h := s.Handoffs
	s.Independent = dutyShare(h["independent"], h["independent"]+h["needs_help"])
	n := len(times)
	s.Evidence = DutyEvidenceTiming{Valid: n, Missing: s.Signals - n}
	if n > 0 {
		slices.Sort(times)
		median := (times[(n-1)/2] + times[n/2]) / 2
		p90 := times[(9*n+9)/10-1]
		s.Evidence.MedianSeconds = &median
		s.Evidence.P90Seconds = &p90
	}
}

func weekObservation(state string) string {
	switch state {
	case evalHealthy, evalBreached:
		return "observed"
	case evalMissing, evalStale, evalInsufficient:
		return "no_data"
	case evalError:
		return "query_error"
	default:
		return "not_evaluated"
	}
}

func recoveryReview(outcome string) bool {
	switch outcome {
	case "supported", "incorrect", "unclear", "not_checked":
		return true
	}
	return false
}
func transferReview(outcome string) bool {
	switch outcome {
	case "independent", "needs_help", "not_checked":
		return true
	}
	return false
}

func currentOutcome(it dao.DutyWeekItem) string {
	if it.Kind == "handoff" {
		if transferReview(it.Review.Outcome) {
			return it.Review.Outcome
		}
		return "not_checked"
	}
	switch it.State {
	case model.AlertStateClosed:
		return "manual"
	case model.AlertStateResolved:
		if recoveryReview(it.Review.Outcome) {
			return it.Review.Outcome
		}
		return "not_checked"
	default:
		return "active"
	}
}

func weekAttemptStatus(key string) string {
	switch key {
	case model.VerifyStatusRunning, model.VerifyStatusPending:
		return "pending"
	case model.VerifyStatusCanceled:
		return "cancelled"
	case model.VerifyStatusSucceeded, model.VerifyStatusFailed, model.VerifyStatusInconclusive:
		return key
	default:
		return "error"
	}
}

func (s *DutyWeekSummary) add(it dao.DutyWeekItem, times *[]float64) (DutyWeekRow, error) {
	r := DutyWeekRow{Kind: it.Kind, ID: it.ID, IncidentID: it.IncidentID, OccurredAt: it.OccurredAt.Format(time.RFC3339Nano),
		Version: it.Review.Version, Outcome: currentOutcome(it)}
	if it.Kind == "handoff" {
		s.Handoffs[r.Outcome]++
		return r, nil
	}
	s.Signals++
	r.Observation = weekObservation(it.EvaluationStatus)
	s.Observation[r.Observation]++
	s.Recovery[r.Outcome]++
	r.FirstEvidenceUTC = it.Review.FirstEvidenceUTC
	if r.FirstEvidenceUTC != "" {
		first, err := time.Parse(time.RFC3339Nano, r.FirstEvidenceUTC)
		if err != nil || first.Before(it.OccurredAt) {
			return r, gorm.ErrInvalidData
		}
		*times = append(*times, first.Sub(it.OccurredAt).Seconds())
	}
	if len(it.Attempts) == 0 {
		s.WithoutAttempt++
	} else {
		r.Attempts = dutyAttemptCounts()
		for k, n := range it.Attempts {
			outcome := weekAttemptStatus(k)
			r.Attempts[outcome] += n
			s.Attempts[outcome] += n
		}
	}
	return r, nil
}

// DutyWeek uses cohort membership by UTC trigger/handoff time. Later follow-up
// belongs to its original cohort and the live totals can change after week end.
func (s *Service) DutyWeek(ctx context.Context, u *model.User, project uint64, start, kind string, before uint64, limit int) (*DutyWeekView, error) {
	admin, err := s.dutyAccess(ctx, u, project)
	if err != nil {
		return nil, err
	}
	begin, err := time.Parse(time.DateOnly, start)
	now := s.now().UTC()
	if err != nil || begin.Year() < 1970 || begin.After(now) || begin.Format(time.DateOnly) != start ||
		(kind != "signal" && kind != "handoff") || limit < 1 || limit > 100 {
		return nil, apperrors.BadRequest("请指定 UTC 起始日期、记录类型和每页条数")
	}
	_, machine := authsvc.ServiceAccountFrom(ctx)
	until := begin.AddDate(0, 0, 7)
	result := &DutyWeekView{ProjectID: project, WeekStart: start, EndExclusive: until.Format(time.DateOnly), Kind: kind,
		CanReview: admin && !machine && u != nil && u.ID != 0, CalculatedAt: now,
		Summary: newDutyWeekSummary(), Items: make([]DutyWeekRow, 0, limit)}
	var times []float64
	pruned, err := s.rules.WalkDutyWeek(ctx, project, begin, until, func(it dao.DutyWeekItem) error {
		if it.OccurredAt.After(now) {
			return nil
		}
		row, err := result.Summary.add(it, &times)
		if err != nil {
			return err
		}
		if it.Kind == kind && (before == 0 || it.ID < before) {
			if len(result.Items) < limit {
				result.Items = append(result.Items, row)
			} else {
				result.NextBefore = result.Items[limit-1].ID
			}
		}
		return nil
	})
	if err != nil {
		return nil, dutyError(err)
	}
	// The cleanup policy uses creation time, whereas cohort membership
	// uses trigger time. A warning is conservative, not a count of lost data.
	days := max(0, s.cfg().RetentionDays)
	result.RetentionDays = days
	result.MayBeIncomplete = pruned || days > 0 && begin.Before(now.AddDate(0, 0, -days))
	result.Summary.finish(times)
	return result, nil
}

var reviewTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?Z$`)

func (s *Service) ReviewDutyItem(ctx context.Context, u *model.User, project uint64, in DutyReviewInput) (*DutyReviewReceipt, error) {
	if err := s.requireRuleAdmin(ctx, u, project); err != nil {
		return nil, err
	}
	if _, machine := authsvc.ServiceAccountFrom(ctx); machine || u.ID == 0 {
		return nil, apperrors.Forbidden("人工抽查需使用个人账号")
	}
	now := s.now().UTC()
	at, err := time.Parse(time.RFC3339Nano, in.OccurredAt)
	if err != nil || at.UTC().Format(time.RFC3339Nano) != in.OccurredAt || at.After(now) ||
		in.Version == nil || *in.Version >= math.MaxInt64 || in.ID == 0 || in.ID > math.MaxInt64 {
		return nil, apperrors.BadRequest("请提供原记录时间、编号和版本")
	}
	row := &model.DutyReview{ProjectID: project, Kind: in.Kind, ItemID: in.ID, Version: *in.Version + 1,
		ReviewerID: u.ID, CreatedAt: now, OccurredAt: in.OccurredAt, Outcome: in.Outcome}
	switch in.Kind {
	case "signal":
		if in.FirstEvidenceUTC == nil || (!recoveryReview(in.Outcome) && in.Outcome != "active" && in.Outcome != "manual") {
			return nil, apperrors.BadRequest("请核对告警的抽查结论与证据时间")
		}
		if raw := *in.FirstEvidenceUTC; raw != "" {
			first, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil || !reviewTime.MatchString(raw) || first.Before(at) || first.After(now) {
				return nil, apperrors.BadRequest("证据时间须为 UTC，介于首次触发与现在之间")
			}
			row.FirstEvidenceUTC = first.Format(time.RFC3339Nano)
		}
	case "handoff":
		if !transferReview(in.Outcome) || in.FirstEvidenceUTC != nil && *in.FirstEvidenceUTC != "" {
			return nil, apperrors.BadRequest("交班抽查只记录能否独立接手")
		}
	default:
		return nil, apperrors.BadRequest("不支持的抽查类型")
	}
	err = s.rules.AppendDutyReview(ctx, row, func(it dao.DutyWeekItem) error {
		if it.Kind == "signal" {
			expected := currentOutcome(it)
			canReview := expected == "not_checked" && recoveryReview(in.Outcome)
			if expected != in.Outcome && !canReview {
				return dao.ErrDutyConflict
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, dao.ErrDutyConflict) {
			return nil, apperrors.Conflict("抽查记录或告警状态已变化，请刷新后核对")
		}
		return nil, dutyError(err)
	}
	s.auditDuty(ctx, u, project, in.ID, "review-"+in.Kind)
	return &DutyReviewReceipt{Kind: in.Kind, ID: in.ID, Version: row.Version}, nil
}
