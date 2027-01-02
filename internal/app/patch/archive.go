package patch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Publish only the structured outcome. Package-manager output, host identifiers,
// raw alerts, credentials and operator-supplied names never enter the case.
type outcome struct {
	ProjectID    uint64   `json:"project_id"`
	PlanID       uint64   `json:"plan_id"`
	RunID        uint64   `json:"run_id"`
	DiagnosisID  uint64   `json:"diagnosis_task_id,omitempty"`
	EvidenceIDs  []string `json:"evidence_ids"`
	Targets      int      `json:"targets"`
	Verified     int      `json:"verified"`
	Noncompliant int      `json:"noncompliant"`
	Unknown      int      `json:"unknown"`
	Status       string   `json:"status"`
}

func (s *Service) publishCases(ctx context.Context, now time.Time) error {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("REMEDIATION_CASE_BASE_URL")), "/")
	token := strings.TrimSpace(os.Getenv("REMEDIATION_CASE_TOKEN"))
	if base == "" && token == "" {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || len(token) < 32 {
		return errors.New("invalid remediation case publisher configuration")
	}
	rows, err := s.repo.PendingArchives(ctx, now)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range rows {
		ok, err := s.repo.ClaimArchive(ctx, p, now)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := s.publishCase(ctx, base, token, p); err != nil {
			errs = append(errs, fmt.Errorf("archive plan %d: %w", p.ID, err))
		}
	}
	return errors.Join(errs...)
}
func (s *Service) publishCase(ctx context.Context, base, token string, p *model.PatchPlan) error {
	run, err := s.repo.GetAssessmentRun(ctx, p.VerificationRunID)
	if err != nil {
		return err
	}
	if run.PlanID != p.ID || run.ProjectID != p.ProjectID {
		return errors.New("invalid assessment binding")
	}
	rows, err := s.repo.ListAssessments(ctx, run.ID)
	if err != nil {
		return err
	}
	targets, err := s.repo.ListPlanTargets(ctx, p.ID)
	if err != nil {
		return err
	}
	if len(rows) != len(targets) || len(rows) != run.AgentsTotal {
		return errors.New("missing assessment records")
	}
	data := outcome{ProjectID: p.ProjectID, PlanID: p.ID, RunID: run.ID, Targets: len(targets), Status: p.Status, Noncompliant: run.AgentsNonCompliant, Unknown: run.AgentsFailed}
	for _, a := range rows {
		if a.ProjectID != p.ProjectID {
			return errors.New("unexpected project binding")
		}
		data.EvidenceIDs = append(data.EvidenceIDs, a.EvidenceID)
	}
	for _, t := range targets {
		if t.Stage == model.PatchStageDone && t.VerificationID != "" && t.VerifiedAt != nil {
			data.Verified++
			data.EvidenceIDs = append(data.EvidenceIDs, t.VerificationID)
		}
	}
	var refs []string
	if p.EvidenceRefsJSON != "" {
		if err := json.Unmarshal([]byte(p.EvidenceRefsJSON), &refs); err != nil {
			return err
		}
	}
	for _, ref := range refs {
		if id, ok := strings.CutPrefix(ref, "diagnosis:"); ok {
			data.DiagnosisID, _ = strconv.ParseUint(id, 10, 64)
			data.EvidenceIDs = append(data.EvidenceIDs, "diag-"+id)
		} else if !strings.HasPrefix(ref, "artifact:") && !strings.HasPrefix(ref, "alert:") {
			data.EvidenceIDs = append(data.EvidenceIDs, ref)
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/incident-cases/remediation", bytes.NewReader(raw))
	if err != nil {
		return errors.New("invalid archive endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{Timeout: 4 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("archive endpoint unavailable")
	}
	defer func() { _ = resp.Body.Close() }()
	var response struct {
		Code int `json:"code"`
		Data struct {
			CaseID string `json:"case_id"`
		} `json:"data"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&response) != nil || response.Code != 0 || !strings.HasPrefix(response.Data.CaseID, "case_") || len(response.Data.CaseID) > 64 {
		return fmt.Errorf("archive failed (HTTP %d)", resp.StatusCode)
	}
	return s.repo.UpdatePlan(ctx, p.ID, map[string]any{"case_id": response.Data.CaseID, "case_next_attempt": nil})
}
