package verify

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

// SampleComparison is a fresh, read-only view of a saved attempt. It does
// not determine when samples arrived or assign a replacement verdict.
type SampleComparison struct {
	ProjectID      uint64             `json:"project_id"`
	TaskID         uint64             `json:"task_id"`
	AttemptID      int                `json:"attempt_id"`
	EvidenceID     string             `json:"evidence_id"`
	Archived       bool               `json:"archived"`
	CheckedAt      time.Time          `json:"checked_at"`
	BaselineWindow Window             `json:"baseline_window"`
	VerifyWindow   Window             `json:"verify_window"`
	Metrics        []MetricComparison `json:"metrics"`
	Changed        bool               `json:"changed"`
}

type MetricComparison struct {
	Selector string           `json:"selector"`
	Before   SampleDifference `json:"before"`
	After    SampleDifference `json:"after"`
}

type SampleDifference struct {
	Saved   Summary  `json:"saved"`
	Current Summary  `json:"current"`
	Changed bool     `json:"changed"`
	Fields  []string `json:"fields"`
}

func sampleDifference(saved, current Summary) SampleDifference {
	d := SampleDifference{Saved: saved, Current: current, Fields: []string{}}
	add := func(name string, changed bool) {
		if changed {
			d.Fields = append(d.Fields, name)
		}
	}
	add("count", saved.Count != current.Count)
	// Missing windows have zero-valued placeholders. A placeholder must
	// never be presented as a measured zero or a change in an aggregate.
	if saved.Count > 0 && current.Count > 0 {
		add("incomplete", saved.Incomplete != current.Incomplete)
		add("first_unix", saved.FirstUnix != current.FirstUnix)
		add("last_unix", saved.LastUnix != current.LastUnix)
		add("avg", saved.Avg != current.Avg)
		add("min", saved.Min != current.Min)
		add("max", saved.Max != current.Max)
		add("p50", saved.P50 != current.P50)
		add("p95", saved.P95 != current.P95)
		add("p99", saved.P99 != current.P99)
	}
	d.Changed = len(d.Fields) > 0
	return d
}

// Closed windows must be the ones the worker originally read. Never
// substitute today's time range or a client-provided metric or target.
func validComparison(v *View) bool {
	ev := v.Evidence
	if ev == nil || ev.EvidenceID != v.EvidenceID || ev.Verdict != v.Status ||
		v.BaselineAt == nil || v.VerifyAt == nil || v.ResourceID == "" || v.FinishedAt == nil ||
		(v.Status != model.VerifyStatusSucceeded && v.Status != model.VerifyStatusFailed && v.Status != model.VerifyStatusInconclusive) {
		return false
	}
	b, a := ev.BaselineWindow, ev.VerifyWindow
	if !b.To.Equal(*v.BaselineAt) || !a.From.Equal(*v.VerifyAt) || b.From.IsZero() || a.To.IsZero() ||
		!b.From.Before(b.To) || !a.From.Before(a.To) || b.To.After(a.From) || ev.GeneratedAt.Before(a.To) ||
		b.To.Sub(b.From).Seconds() != float64(v.BaselineWindowSec) || a.To.Sub(a.From).Seconds() != float64(v.VerifyWindowSec) {
		return false
	}
	if len(ev.Metrics) == 0 || len(ev.Metrics) != len(v.Thresholds) || !coversAlert(v.CaseRef, v.Selectors, v.Thresholds) {
		return false
	}
	known := make(map[string]Selector, len(v.Selectors))
	for _, sel := range v.Selectors {
		if _, ok := known[sel.Key()]; ok || sel.Validate() != nil {
			return false
		}
		known[sel.Key()] = sel
	}
	for i, m := range ev.Metrics {
		sel, ok := known[m.Selector]
		th := v.Thresholds[i]
		if !ok || sel.TargetLabel != m.TargetLabel || sel.TargetValue != m.TargetValue || th.Validate() != nil ||
			th.Selector != m.Selector || th.MinPct != m.Threshold || th.Direction != m.Direction || m.Before.Count < 0 || m.After.Count < 0 {
			return false
		}
	}
	return true
}

func (s *Service) comparisonAttempt(ctx context.Context, operator *model.User, projectID, taskID uint64, attempt int, evidence string) (*model.VerificationTask, *View, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, nil, err
	}
	row, err := s.tasks.GetByID(ctx, taskID)
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && row.ProjectID != projectID) {
		return nil, nil, apperrors.NotFound("verification task not found")
	}
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "load verification task failed", err)
	}
	conflict := apperrors.Conflict("该轮复测的证据、对象或窗口无法核对，请刷新复测记录")
	if attempt > row.AttemptID {
		return nil, nil, conflict
	}
	current := s.toView(row)
	v := current
	if attempt < row.AttemptID {
		saved, err := s.tasks.Attempt(ctx, taskID, attempt)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, conflict
		}
		if err != nil {
			return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "load verification attempt failed", err)
		}
		v = &View{}
		if json.Unmarshal([]byte(saved.SnapshotJSON), v) != nil || v.ID != row.ID || v.AttemptID != attempt ||
			v.ProjectID != row.ProjectID || v.AgentID != row.AgentID || v.ResourceID != row.ResourceID ||
			v.DiagnosisTaskID != row.DiagnosisTaskID || v.CaseRef != row.CaseRef ||
			v.BaselineWindowSec != row.BaselineWindowSec || v.VerifyWindowSec != row.VerifyWindowSec || v.VerifyAfterSec != row.VerifyAfterSec ||
			!slices.Equal(v.Selectors, current.Selectors) || !slices.Equal(v.Thresholds, current.Thresholds) {
			return nil, nil, conflict
		}
		v.Archived = true
	}
	if v.EvidenceID != evidence || !validComparison(v) {
		return nil, nil, conflict
	}
	node, err := s.agents.GetByID(ctx, row.AgentID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "load verification agent failed", err)
	}
	if node == nil || node.ProjectID != row.ProjectID || node.AgentUUID != row.ResourceID {
		return nil, nil, conflict
	}
	if err = validateAlertBinding(ctx, node, row.CaseRef, row.DiagnosisTaskID, v.Selectors); err != nil {
		return nil, nil, err
	}
	return row, v, nil
}

// CompareSamples rereads only the two saved windows. Recheck access and
// identity after the queries so a mid-read move cannot expose another
// resource. Any error invalidates the whole comparison.
func (s *Service) CompareSamples(ctx context.Context, operator *model.User, projectID, taskID uint64, attempt int, evidence string) (*SampleComparison, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if projectID == 0 || taskID == 0 || attempt <= 0 || strings.TrimSpace(evidence) == "" || len(evidence) > 128 {
		return nil, apperrors.BadRequest("invalid verification comparison")
	}
	row, v, err := s.comparisonAttempt(ctx, operator, projectID, taskID, attempt, evidence)
	if err != nil {
		return nil, err
	}
	ev := v.Evidence
	read := func(w Window) (map[string]Summary, error) {
		summaries, err := s.sampleWindow(ctx, row, w.From, w.To)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "verification sample query failed", err)
		}
		if len(summaries) != len(v.Selectors) {
			return nil, apperrors.Conflict("verification target changed")
		}
		return summaries, nil
	}
	before, err := read(ev.BaselineWindow)
	if err != nil {
		return nil, err
	}
	after, err := read(ev.VerifyWindow)
	if err != nil {
		return nil, err
	}
	_, checked, err := s.comparisonAttempt(ctx, operator, projectID, taskID, attempt, evidence)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(v, checked) {
		return nil, apperrors.Conflict("verification attempt changed, reload and retry")
	}
	out := &SampleComparison{ProjectID: projectID, TaskID: taskID, AttemptID: attempt, EvidenceID: evidence, Archived: v.Archived,
		BaselineWindow: ev.BaselineWindow, VerifyWindow: ev.VerifyWindow, CheckedAt: s.now()}
	for _, m := range ev.Metrics {
		item := MetricComparison{Selector: m.Selector, Before: sampleDifference(m.Before, before[m.Selector]), After: sampleDifference(m.After, after[m.Selector])}
		out.Changed = out.Changed || item.Before.Changed || item.After.Changed
		out.Metrics = append(out.Metrics, item)
	}
	return out, nil
}
