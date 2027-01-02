// Package remediation 处置（Remediation）：TuxBuddy 原生的「证据 → 处置 → 验证」入口。
//
// 与 bk-lite 的 job/patch 模块化 CRUD 不同：本域不新造执行引擎，而是把
// 漏洞发现、基线评估证据、私有仓库可得性聚合成**待修复清单**（Backlog），
// 并支持从清单 / 诊断证据一键创建带证据引用的补丁治理计划（底层复用 patch 域）。
// 计划通过 patch.apply 审批凭证执行，结束后由验证/复评产出证据，可回填 AI 诊断。
package remediation

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	evidencesvc "github.com/tuxbuddy/manage-service/internal/app/evidence"
	patchsvc "github.com/tuxbuddy/manage-service/internal/app/patch"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Service 处置域服务：只读聚合 + 复用 patch 域创建计划。
type Service struct {
	patch    *patchsvc.Service
	projects *projectsvc.Service
	vulns    *dao.VulnRepository
	agents   *dao.AgentRepository
	patches  *dao.PatchRepository
	nowFn    func() time.Time
}

// NewService 构造处置域服务（patch 为 nil 时自建，单测形态）。
func NewService(patch *patchsvc.Service) *Service {
	if patch == nil {
		patch = patchsvc.NewService(nil)
	}
	return &Service{
		patch: patch, projects: projectsvc.NewService(), vulns: dao.NewVulnRepository(),
		agents: dao.NewAgentRepository(), patches: dao.NewPatchRepository(), nowFn: time.Now,
	}
}

// severityRank 优先级权重：CRITICAL=4 … UNKNOWN=0。
func severityRank(sev string) int {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case model.PatchSeverityCritical:
		return 4
	case model.PatchSeverityHigh:
		return 3
	case model.PatchSeverityMedium:
		return 2
	case model.PatchSeverityLow:
		return 1
	}
	return 0
}

// BacklogItem 一条待修复项（证据驱动的处置单元）。
type BacklogItem struct {
	FindingID        uint64 `json:"finding_id"`
	AgentID          uint64 `json:"agent_id"`
	ResourceID       string `json:"resource_id"`
	Hostname         string `json:"hostname"`
	AdvisoryID       string `json:"advisory_id"`
	CVE              string `json:"cve,omitempty"`
	Package          string `json:"package"`
	Severity         string `json:"severity"`
	InstalledVersion string `json:"installed_version,omitempty"`
	FixedVersion     string `json:"fixed_version"`
	RepoAvailable    bool   `json:"repo_available"`
	RepoID           uint64 `json:"repo_id,omitempty"`
	LastAssessment   string `json:"last_assessment,omitempty"`
	EvidenceID       string `json:"evidence_id,omitempty"`
	EvidenceQuality  string `json:"evidence_quality,omitempty"`
	Priority         int    `json:"priority"`
}

// Backlog 项目待修复清单。
type Backlog struct {
	ProjectID   uint64         `json:"project_id"`
	GeneratedAt time.Time      `json:"generated_at"`
	Total       int            `json:"total"`
	BySeverity  map[string]int `json:"by_severity"`
	Items       []BacklogItem  `json:"items"`
}

// Backlog 聚合 open 漏洞发现 + 仓库可得性 + 最近一次评估结论/证据。
func (s *Service) Backlog(ctx context.Context, operator *model.User, projectID uint64) (*Backlog, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	// 1) open 且带 fixed_version 的漏洞发现（分页穷举）。
	findings := make([]*model.VulnerabilityFinding, 0)
	for page := 1; ; page++ {
		rows, _, err := s.vulns.ListForProject(ctx, projectID, dao.VulnFilter{Status: model.VulnStatusOpen, Page: page, PageSize: 200})
		if err != nil {
			return nil, errors.Wrap(errors.CodeDBError, "list vulnerability findings failed", err)
		}
		if len(rows) == 0 {
			break
		}
		findings = append(findings, rows...)
		if len(rows) < 200 {
			break
		}
	}
	// 2) 补丁目录中的仓库可得性（package@fixed -> repo_id）。
	repoByPkg := map[string]uint64{}
	for page := 1; ; page++ {
		rows, total, err := s.patches.ListCatalog(ctx, projectID, "", "", page, 200)
		if err != nil {
			return nil, errors.WrapDB(err)
		}
		for _, row := range rows {
			if row.RepoID != 0 {
				repoByPkg[row.PackageName+"@"+row.FixedVersion+"|"+row.Arch+"|"+row.Distro] = row.RepoID
			}
		}
		if int64(page*200) >= total || len(rows) < 200 {
			break
		}
	}
	// 3) 最近一次评估（合规状态 + evidence_id）。
	assessByAgent := map[uint64]*model.PatchAssessment{}
	rows, err := s.patches.LatestAgentAssessments(ctx, projectID)
	if err != nil {
		return nil, errors.WrapDB(err)
	}
	for _, a := range rows {
		assessByAgent[a.AgentID] = a
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, errors.WrapDB(err)
	}
	agentByID := map[uint64]*model.Agent{}
	for _, a := range agents {
		agentByID[a.ID] = a
	}
	out := &Backlog{ProjectID: projectID, GeneratedAt: s.nowFn().UTC(), BySeverity: map[string]int{}, Items: []BacklogItem{}}
	for _, f := range findings {
		if f == nil || agentByID[f.AgentID] == nil || strings.TrimSpace(f.FixedVersion) == "" {
			continue
		}
		sev := strings.ToUpper(strings.TrimSpace(f.Severity))
		if sev == "" {
			sev = model.PatchSeverityUnknown
		}
		item := BacklogItem{FindingID: f.ID, AgentID: f.AgentID, AdvisoryID: f.VulnerabilityID, CVE: f.CVEID,
			Package: f.PackageName, Severity: sev, InstalledVersion: f.InstalledVersion, FixedVersion: f.FixedVersion}
		if a := agentByID[f.AgentID]; a != nil {
			item.ResourceID = a.AgentUUID
			item.Hostname = a.Hostname
		}
		if repoID, ok := repoByPkg[f.PackageName+"@"+f.FixedVersion+"|"+f.Arch+"|"+f.Ecosystem]; ok {
			item.RepoAvailable = true
			item.RepoID = repoID
		}
		if as := assessByAgent[f.AgentID]; as != nil && as.ResourceID == item.ResourceID {
			item.LastAssessment = as.ComplianceStatus
			item.EvidenceID = as.EvidenceID
			item.EvidenceQuality = as.EvidenceQuality
		}
		item.Priority = severityRank(sev) * 10
		if item.RepoAvailable {
			item.Priority++
		}
		if item.EvidenceID != "" {
			item.Priority++
		}
		out.Items = append(out.Items, item)
		out.BySeverity[sev]++
	}
	sort.SliceStable(out.Items, func(i, j int) bool {
		if out.Items[i].Priority != out.Items[j].Priority {
			return out.Items[i].Priority > out.Items[j].Priority
		}
		if out.Items[i].AgentID != out.Items[j].AgentID {
			return out.Items[i].AgentID < out.Items[j].AgentID
		}
		return out.Items[i].Package < out.Items[j].Package
	})
	out.Total = len(out.Items)
	return out, nil
}

// CreatePlanInput 从待修复清单创建补丁治理计划。必须显式选择主机，支持进一步限定发现条目。
type CreatePlanInput struct {
	FindingIDs      []uint64            `json:"finding_ids,omitempty"`
	Policy          patchsvc.PlanPolicy `json:"policy"`
	Name            string              `json:"name"`
	AgentIDs        []uint64            `json:"agent_ids,omitempty"`
	MinSeverity     string              `json:"min_severity,omitempty"`
	EvidenceRefs    []string            `json:"evidence_refs,omitempty"`
	DiagnosisTaskID uint64              `json:"diagnosis_task_id,omitempty"`
	AlertID         uint64              `json:"alert_id,omitempty"`
}

// defaultBaselineName 默认基线名（按最低严重度区分，便于复用）。
func defaultBaselineName(sev string) string {
	return "处置默认基线（" + sev + "）"
}

func normalizeMinSeverity(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case model.PatchSeverityCritical, model.PatchSeverityHigh, model.PatchSeverityMedium, model.PatchSeverityLow:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
	return model.PatchSeverityHigh
}

func (s *Service) ensureDefaultBaseline(ctx context.Context, operator *model.User, projectID uint64, sev string) (uint64, error) {
	name := defaultBaselineName(sev)
	rows, err := s.patch.ListBaselines(ctx, operator, projectID)
	if err != nil {
		return 0, err
	}
	for _, b := range rows {
		var rules patchsvc.BaselineRules
		var selector patchsvc.TargetSelector
		if b.Name == name && json.Unmarshal(b.Rules, &rules) == nil && rules.MinSeverity == sev && len(rules.IncludeCVEs) == 0 && len(rules.ExcludePackages) == 0 && json.Unmarshal(b.Selector, &selector) == nil && len(selector.AgentIDs) == 0 && len(selector.ClusterIDs) == 0 && selector.OSFamily == "" && selector.Arch == "" && !selector.ExcludeOffline {
			return b.ID, nil
		}
	}
	b, err := s.patch.CreateBaseline(ctx, operator, projectID, patchsvc.BaselineInput{
		Name: name, Description: "由处置入口自动创建的默认基线（最低严重度 " + sev + "）",
		Rules: patchsvc.BaselineRules{MinSeverity: sev},
	})
	if err != nil {
		return 0, err
	}
	return b.ID, nil
}

// CreatePlan 从待修复清单/诊断证据一键创建补丁治理计划（origin=remediation）。
func (s *Service) CreatePlan(ctx context.Context, operator *model.User, projectID uint64, in CreatePlanInput) (*patchsvc.PlanView, error) {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.BadRequest("name is required")
	}
	if len(in.AgentIDs) == 0 || len(in.AgentIDs) > 500 || len(in.EvidenceRefs) > 50 || len(in.FindingIDs) > 1000 {
		return nil, errors.BadRequest("select 1-500 agents, at most 1000 findings and 50 evidence records")
	}
	hosts, err := s.agents.GetByIDs(ctx, in.AgentIDs)
	if err != nil {
		return nil, errors.WrapDB(err)
	}
	if len(hosts) != len(in.AgentIDs) {
		return nil, errors.BadRequest("unknown or duplicate target")
	}
	for _, host := range hosts {
		if host.ProjectID != projectID || host.AgentUUID == "" {
			return nil, errors.Forbidden("target outside project")
		}
	}
	match := func(agent uint64, resource string) bool {
		a := hosts[agent]
		return a != nil && resource != "" && a.AgentUUID == resource
	}
	refs := []string{}
	seen := map[string]bool{}
	add := func(ref string) {
		if !seen[ref] {
			refs = append(refs, ref)
			seen[ref] = true
		}
	}
	artifact := ""
	if in.DiagnosisTaskID > 0 {
		task, err := dao.NewDiagnosisRepository().GetByID(ctx, in.DiagnosisTaskID)
		if err != nil {
			return nil, errors.NotFound("diagnosis task not found")
		}
		if task.ProjectID != projectID || len(hosts) != 1 || !match(task.AgentID, task.ResourceID) || task.Status != model.DiagnosisTaskSucceeded {
			return nil, errors.Forbidden("successful diagnosis for this target required")
		}
		if task.ArtifactID > 0 {
			artifact = fmt.Sprintf("artifact:%d", task.ArtifactID)
		}
	}
	evidence := evidencesvc.NewService()
	for _, ref := range in.EvidenceRefs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return nil, errors.BadRequest("empty evidence reference")
		}
		if artifact != "" && ref == artifact {
			add(ref)
			continue
		}
		result, err := evidence.List(ctx, operator, projectID, evidencesvc.Filter{EvidenceID: ref, Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(result.List) != 1 {
			return nil, errors.NotFound("evidence not found")
		}
		rec := result.List[0]
		if rec.Quality != "valid" || !match(rec.AgentID, rec.ResourceID) {
			return nil, errors.Forbidden("evidence unrelated to selected target or insufficient quality")
		}
		add(ref)
	}
	if in.DiagnosisTaskID > 0 {
		add(fmt.Sprintf("diagnosis:%d", in.DiagnosisTaskID))
	}
	if artifact != "" {
		add(artifact)
	}
	if in.AlertID > 0 {
		row, err := dao.NewAlertRepository().GetInstance(ctx, in.AlertID)
		if err != nil {
			return nil, errors.NotFound("alert not found")
		}
		a := hosts[row.AgentID]
		if row.ProjectID != projectID || len(hosts) != 1 || a == nil || row.ResourceID != "" && row.ResourceID != a.AgentUUID || in.DiagnosisTaskID != 0 && row.DiagnosisTaskID != 0 && row.DiagnosisTaskID != in.DiagnosisTaskID {
			return nil, errors.Forbidden("alert unrelated to target or diagnosis")
		}
		add(fmt.Sprintf("alert:%d", row.ID))
	}
	sev := normalizeMinSeverity(in.MinSeverity)
	baselineID, err := s.ensureDefaultBaseline(ctx, operator, projectID, sev)
	if err != nil {
		return nil, err
	}
	plan, err := s.patch.CreatePlan(ctx, operator, projectID, patchsvc.PlanInput{
		Name: name, BaselineID: baselineID, Selector: patchsvc.TargetSelector{AgentIDs: in.AgentIDs},
		FindingIDs: in.FindingIDs, Policy: in.Policy, Origin: "remediation", EvidenceRefs: refs,
	})
	if err != nil {
		return nil, err
	}
	return s.patch.GetPlan(ctx, operator, projectID, plan.ID)
}

// GetPlan 处置计划详情（复用 patch 计划视图）。
func (s *Service) GetPlan(ctx context.Context, operator *model.User, projectID, planID uint64) (*patchsvc.PlanView, error) {
	return s.patch.GetPlan(ctx, operator, projectID, planID)
}

// DiagnosisSuggestion 诊断 → 处置建议（只读）：把诊断任务指向的节点与项目内
// 待修复项（open 漏洞发现 + 修复版本）关联，并给出可直接提交的处置计划入参；
// 真正执行仍需创建计划、patch.apply 一次性审批凭证与节点本地策略。
type DiagnosisSuggestion struct {
	DiagnosisTaskID uint64          `json:"diagnosis_task_id"`
	AgentID         uint64          `json:"agent_id"`
	ResourceID      string          `json:"resource_id,omitempty"`
	Items           []BacklogItem   `json:"items"`
	SuggestedPlan   CreatePlanInput `json:"suggested_plan"`
	Note            string          `json:"note,omitempty"`
}

// SuggestFromDiagnosis 基于诊断任务给出该节点的处置建议（不改库、不执行）。
func (s *Service) SuggestFromDiagnosis(ctx context.Context, operator *model.User, projectID, diagnosisTaskID uint64) (*DiagnosisSuggestion, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if diagnosisTaskID == 0 {
		return nil, errors.BadRequest("diagnosis_task_id is required")
	}
	task, err := dao.NewDiagnosisRepository().GetByID(ctx, diagnosisTaskID)
	if err != nil {
		return nil, errors.NotFound("diagnosis task not found")
	}
	if task.ProjectID != projectID {
		return nil, errors.Forbidden("diagnosis task does not belong to this project")
	}
	agent, err := s.agents.GetByID(ctx, task.AgentID)
	if err != nil || task.Status != model.DiagnosisTaskSucceeded || agent.ProjectID != projectID || task.ResourceID == "" || agent.AgentUUID != task.ResourceID {
		return nil, errors.Forbidden("completed diagnosis for a current project agent required")
	}
	backlog, err := s.Backlog(ctx, operator, projectID)
	if err != nil {
		return nil, err
	}
	out := &DiagnosisSuggestion{DiagnosisTaskID: task.ID, AgentID: task.AgentID, ResourceID: task.ResourceID, Items: []BacklogItem{}}
	for _, item := range backlog.Items {
		if item.AgentID == task.AgentID {
			out.Items = append(out.Items, item)
		}
	}
	suggested := CreatePlanInput{
		Name: fmt.Sprintf("诊断 #%d 建议处置", task.ID), AgentIDs: []uint64{task.AgentID},
		MinSeverity: model.PatchSeverityHigh, DiagnosisTaskID: task.ID,
	}
	if task.ArtifactID > 0 {
		suggested.EvidenceRefs = []string{fmt.Sprintf("artifact:%d", task.ArtifactID)}
	}
	for _, item := range out.Items {
		if severityRank(item.Severity) >= severityRank(model.PatchSeverityHigh) {
			suggested.FindingIDs = append(suggested.FindingIDs, item.FindingID)
		}
	}
	out.Note = "同一主机上的待修复项，尚未证明与诊断现象存在因果关系。请核对补丁和证据后再审批。"
	out.SuggestedPlan = suggested
	if len(out.Items) == 0 {
		out.Note = "该节点当前没有可修复的漏洞发现（open 且带 fixed_version）"
	}
	return out, nil
}

// SuggestFromAlert follows the existing diagnosis link. It never launches a
// diagnosis, creates a plan, or guesses targets for unresolved alerts.
func (s *Service) SuggestFromAlert(ctx context.Context, operator *model.User, project, alertID uint64) (*DiagnosisSuggestion, error) {
	if _, err := s.projects.Get(ctx, operator, project); err != nil {
		return nil, err
	}
	alert, err := dao.NewAlertRepository().GetInstance(ctx, alertID)
	if err != nil || alert.ProjectID != project {
		return nil, errors.NotFound("alert not found")
	}
	if alert.AgentID == 0 || alert.DiagnosisTaskID == 0 {
		return nil, errors.BadRequest("alert has no linked diagnosis")
	}
	suggestion, err := s.SuggestFromDiagnosis(ctx, operator, project, alert.DiagnosisTaskID)
	if err != nil {
		return nil, err
	}
	if suggestion.AgentID != alert.AgentID || alert.ResourceID != "" && suggestion.ResourceID != alert.ResourceID {
		return nil, errors.Forbidden("diagnosis does not match this alert")
	}
	suggestion.SuggestedPlan.AlertID = alert.ID
	return suggestion, nil
}
