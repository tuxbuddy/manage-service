package patch

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	alertsvc "github.com/tuxbuddy/manage-service/internal/app/alert"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type RiskOwner struct {
	Owner    string `json:"owner"`
	Source   string `json:"source"`
	Agents   int    `json:"agents"`
	Critical int    `json:"critical"`
	Open     int    `json:"open"`
	Fixable  int    `json:"fixable"`
}
type RiskSummary struct {
	ProjectID      uint64           `json:"project_id"`
	OpenTotal      int64            `json:"open_total"`
	SeverityCounts map[string]int64 `json:"severity_counts"`
	FixableTotal   int64            `json:"fixable_total"`
	Owners         []*RiskOwner     `json:"owners"`
}

func (s *Service) RiskSummary(ctx context.Context, operator *model.User, projectID uint64) (*RiskSummary, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	hosts := map[uint64]*model.Agent{}
	for _, a := range agents {
		hosts[a.ID] = a
	}
	out := &RiskSummary{ProjectID: projectID, SeverityCounts: map[string]int64{}, Owners: []*RiskOwner{}}
	byAgent := map[uint64]*RiskOwner{}
	ids := []uint64{}
	for page := 1; ; page++ {
		findings, total, err := s.vulns.ListForProject(ctx, projectID, dao.VulnFilter{Status: model.VulnStatusOpen, Page: page, PageSize: 200})
		if err != nil {
			return nil, apperrors.WrapDB(err)
		}
		for _, f := range findings {
			a := hosts[f.AgentID]
			if a == nil {
				continue
			}
			info := byAgent[a.ID]
			if info == nil {
				info = &RiskOwner{Owner: strings.TrimSpace(a.Maintainer), Source: "manage", Agents: 1}
				byAgent[a.ID] = info
				ids = append(ids, a.ID)
			}
			sev := normalizeSeverity(f.Severity)
			out.SeverityCounts[sev]++
			out.OpenTotal++
			info.Open++
			if sev == model.PatchSeverityCritical {
				info.Critical++
			}
			if validPin(a.OSFamily, f.PackageName, f.FixedVersion) {
				info.Fixable++
				out.FixableTotal++
			}
		}
		if len(findings) < 200 || int64(page*200) >= total {
			break
		}
	}
	svc := agentsvc.NewService()
	for i := 0; i < len(ids); i += 100 {
		rows, err := svc.AssetContexts(ctx, operator, projectID, ids[i:min(i+100, len(ids))])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			id, e := strconv.ParseUint(row.AgentID, 10, 64)
			if e != nil || byAgent[id] == nil || row.State != "linked" || row.ResourceID != hosts[id].AgentUUID {
				continue
			}
			owners := append([]string{}, row.HostOwners...)
			if len(owners) == 0 {
				for _, app := range row.Applications {
					owners = append(owners, app.Owners...)
				}
			}
			if len(owners) == 0 {
				owners = append(owners, row.EnvironmentOwners...)
			}
			if len(owners) > 0 {
				sort.Strings(owners)
				byAgent[id].Owner = strings.Join(owners, ", ")
				byAgent[id].Source = "ark"
			}
		}
	}
	groups := map[string]*RiskOwner{}
	for _, x := range byAgent {
		if x.Owner == "" {
			x.Source = "unassigned"
			x.Owner = "未分配"
		}
		key := x.Source + "/" + x.Owner
		if g := groups[key]; g != nil {
			g.Agents++
			g.Open += x.Open
			g.Critical += x.Critical
			g.Fixable += x.Fixable
		} else {
			groups[key] = x
			out.Owners = append(out.Owners, x)
		}
	}
	sort.Slice(out.Owners, func(i, j int) bool {
		a, b := out.Owners[i], out.Owners[j]
		if a.Critical != b.Critical {
			return a.Critical > b.Critical
		}
		if a.Open != b.Open {
			return a.Open > b.Open
		}
		if a.Owner != b.Owner {
			return a.Owner < b.Owner
		}
		return a.Source < b.Source
	})
	return out, nil
}

type assessmentAlerts interface {
	IngestExternal(context.Context, []alertsvc.InboundAlert) (alertsvc.IngestSummary, error)
}

// A single incident per schedule. No host id is set on this project-level
// notification, so a failed assessment cannot initiate a node diagnosis.
func (s *Service) WithAssessmentAlerts(alerts assessmentAlerts) {
	s.notify = func(ctx context.Context, sched *model.PatchSchedule, run *model.PatchAssessmentRun, runErr error) error {
		state, msg := "firing", "补丁基线评估失败，请查看调度记录"
		if runErr == nil && run != nil {
			if run.Status == model.PatchRunSucceeded && run.AgentsNonCompliant == 0 && run.AgentsFailed == 0 {
				state = "resolved"
			}
			msg = fmt.Sprintf("补丁评估 #%d %s，%d 台未达标，%d 台证据不足", run.ID, run.Status, run.AgentsNonCompliant, run.AgentsFailed)
		}
		result, err := alerts.IngestExternal(ctx, []alertsvc.InboundAlert{{
			Source: "patch", Status: state, Fingerprint: fmt.Sprintf("patch-%d-%d", sched.ProjectID, sched.ID),
			Labels:      map[string]string{"alertname": "patch.assessment", "project_id": fmt.Sprint(sched.ProjectID), "severity": "warning", "baseline": fmt.Sprint(sched.BaselineID)},
			Annotations: map[string]string{"summary": msg},
		}})
		if err == nil && result.Rejected != 0 {
			return fmt.Errorf("assessment alert rejected for project %d", sched.ProjectID)
		}
		return err
	}
}
func csvValue(v string) string {
	cleaned := strings.TrimSpace(v)
	if cleaned != "" && strings.ContainsAny(cleaned[:1], "=+-@") || strings.HasPrefix(v, "\t") || strings.HasPrefix(v, "\r") {
		return "'" + v
	}
	return v
}
func (s *Service) ExportReport(ctx context.Context, user *model.User, project, run uint64) ([]byte, error) {
	d, err := s.GetAssessmentDetail(ctx, user, project, run)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"project", "run", "agent", "resource", "hostname", "compliance", "quality", "reason", "evidence_id", "evaluated_at", "package", "installed", "required", "status", "advisory", "detail"}); err != nil {
		return nil, err
	}
	for _, a := range d.Assessments {
		rows, err := s.repo.ListAssessmentItems(ctx, a.ID)
		if err != nil {
			return nil, apperrors.WrapDB(err)
		}
		if len(rows) == 0 {
			rows = []*model.PatchAssessmentItem{{}}
		}
		for _, r := range rows {
			values := []string{fmt.Sprint(project), fmt.Sprint(run), fmt.Sprint(a.AgentID), a.ResourceID, a.Hostname, a.ComplianceStatus, a.EvidenceQuality, a.EvidenceReason, a.EvidenceID, a.EvaluatedAt.UTC().Format(time.RFC3339), r.PackageName, r.InstalledVersion, r.RequiredVersion, r.Status, r.AdvisoryID, r.Reason}
			for i := range values {
				values[i] = csvValue(values[i])
			}
			if err := w.Write(values); err != nil {
				return nil, err
			}
		}
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}
