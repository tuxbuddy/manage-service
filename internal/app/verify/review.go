package verify

import (
	"strings"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A conclusion shared via an alert needs a criterion for each selected
// aggregate. Standalone callers may still collect extra reference gauges.
func coversAlert(ref string, selectors []Selector, thresholds []Threshold) bool {
	if !strings.HasPrefix(strings.TrimSpace(ref), "alert:") {
		return true
	}
	if len(selectors) == 0 || len(selectors) != len(thresholds) {
		return false
	}
	remaining := make(map[string]bool, len(selectors))
	for _, sel := range selectors {
		remaining[sel.Key()] = true
	}
	for _, t := range thresholds {
		if !remaining[t.Selector] || t.Validate() != nil {
			return false
		}
		delete(remaining, t.Selector)
	}
	return len(remaining) == 0
}

// Recompute display metadata for both live tasks and frozen snapshots.
// Never write it back into the evidence or change the configured verdict.
func annotateView(v *View) {
	v.ReviewReason = reviewReason(v)
	v.ReportedQuantiles = nil
	for _, sel := range v.Selectors {
		if sel.Source != "metric" {
			continue
		}
		if q := metricsvc.ReportedQuantile(sel.Name); q != "" {
			if v.ReportedQuantiles == nil {
				v.ReportedQuantiles = make(map[string]string)
			}
			v.ReportedQuantiles[sel.Key()] = q
		}
	}
}

// reviewReason annotates the response, never the evidence or the original
// status. This also runs when reading snapshots saved before the upgrade.
func reviewReason(v *View) string {
	if v.Status != model.VerifyStatusSucceeded && v.Status != model.VerifyStatusFailed {
		return ""
	}
	ev := v.Evidence
	if ev == nil || ev.EvidenceID == "" || ev.EvidenceID != v.EvidenceID || ev.Verdict != v.Status || len(ev.Metrics) == 0 {
		return "missing_evidence"
	}
	for _, m := range ev.Metrics {
		if m.Verdict == VerdictInconclusive {
			continue
		}
		if value, ok := m.Before.Value(aggOf(m.Selector)); ok && value < 0 && m.DeltaBasis != absoluteBaseline {
			return "legacy_signed_baseline"
		}
	}
	if !coversAlert(v.CaseRef, v.Selectors, v.Thresholds) || len(ev.Metrics) != len(v.Thresholds) {
		return "incomplete_criteria"
	}
	return ""
}
