package verify

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// alert:<id> is the console's reserved reference. The server, not a hidden
// form field, binds the alert's agent and immutable instance to both windows.
func validateAlertBinding(ctx context.Context, agent *model.Agent, ref string, diagnosisID uint64, selectors []Selector) error {
	// A standalone case may also reference a diagnosis. It must still
	// identify this exact project, agent, and immutable resource.
	if diagnosisID != 0 {
		task, err := dao.NewDiagnosisRepository().GetByID(ctx, diagnosisID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.Wrap(apperrors.CodeDBError, "load diagnosis failed", err)
		}
		if task == nil || task.ProjectID != agent.ProjectID || task.AgentID != agent.ID || task.ResourceID == "" || task.ResourceID != agent.AgentUUID {
			return apperrors.BadRequest("diagnosis does not match project and agent")
		}
	}
	if !strings.HasPrefix(ref, "alert:") {
		return nil
	}
	id, err := strconv.ParseUint(strings.TrimPrefix(ref, "alert:"), 10, 64)
	if err != nil || id == 0 || ref != "alert:"+strconv.FormatUint(id, 10) {
		return apperrors.BadRequest("invalid alert reference")
	}
	row, err := dao.NewAlertRepository().GetInstance(ctx, id)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return apperrors.Wrap(apperrors.CodeDBError, "load alert failed", err)
	}
	if row == nil || row.ProjectID != agent.ProjectID || row.AgentID != agent.ID || row.ResourceID != agent.AgentUUID {
		return apperrors.BadRequest("alert does not match project and agent")
	}
	if diagnosisID != 0 && row.DiagnosisTaskID != diagnosisID {
		return apperrors.BadRequest("diagnosis does not match alert")
	}
	if row.TargetLabel == "" {
		if row.Source == model.AlertSourceMetric && metricsvc.DefaultLabel(row.Kind) != "" {
			return apperrors.BadRequest("legacy alert has no container identity")
		}
		return nil
	}
	for _, sel := range selectors {
		if row.TargetValue == "" || sel.TargetLabel != row.TargetLabel || sel.TargetValue != row.TargetValue || sel.Source != "metric" || sel.Name != row.Kind {
			return apperrors.BadRequest("selector must match the alert metric and target")
		}
	}
	return nil
}

func targetsReady(selectors []Selector, summaries map[string]Summary) bool {
	for _, sel := range selectors {
		if sel.TargetLabel == "" {
			continue
		}
		s := summaries[sel.Key()]
		if s.Count == 0 || s.Incomplete {
			return false
		}
	}
	return true
}

func bindEvidence(e *Evidence, selectors []Selector) {
	byKey := make(map[string]Selector, len(selectors))
	for _, sel := range selectors {
		byKey[sel.Key()] = sel
	}
	for i := range e.Metrics {
		m := &e.Metrics[i]
		sel := byKey[m.Selector]
		m.TargetLabel, m.TargetValue = sel.TargetLabel, sel.TargetValue
	}
}

// Do not leave a vanished target waiting for a baseline forever. Preserve
// observed counts, and do not fabricate a verification window.
func (s *Service) endPending(ctx context.Context, row *model.VerificationTask, selectors []Selector, summaries map[string]Summary, now time.Time, reason string) error {
	thresholds, err := parseThresholds(row.ThresholdsJSON)
	if err != nil {
		return err
	}
	ev := Evaluate(NewEvidenceID(row.ID, now), now, thresholds, summaries, nil)
	ev.BaselineWindow = Window{From: now.Add(-time.Duration(row.BaselineWindowSec) * time.Second), To: now}
	for i := range ev.Metrics {
		ev.Metrics[i].Reason = reason
	}
	bindEvidence(&ev, selectors)
	raw, err := json.Marshal(ev)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeInternalError, "encode pending verification evidence", err)
	}
	return s.tasks.EndPending(ctx, row, ev.EvidenceID, string(raw), reason, now)
}
