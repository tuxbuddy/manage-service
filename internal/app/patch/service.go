// Package patch 补丁管理（Patch Center）：补丁目录、补丁基线、合规评估、治理计划。
//
// 设计要点（对齐 bk-lite patch_mgmt 的语义，不复制其 Windows/WinRM 目标模型）：
//   - 补丁目录来源于现有漏洞发现（fixed_version）与仓库元数据，不另建补丁源；
//   - 评估基于 agent 包清单 + open 状态的漏洞发现，清单缺失判 unknown，不伪造合规；
//   - 治理计划审批走 approval.ActionPatchApply（绑定目标快照 + 补丁清单 + 策略）；
//   - 执行复用 ops patch_apply 通道（默认关闭、节点本地策略仍具最终拒绝权）。
package patch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/cronx"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	defaultMinSeverity = model.PatchSeverityHigh
	defaultBatchSize   = 10
	approvalTTL        = 30 * time.Minute
)

// Service 补丁管理领域服务。
type Service struct {
	notify    func(context.Context, *model.PatchSchedule, *model.PatchAssessmentRun, error) error
	repo      *dao.PatchRepository
	agents    *dao.AgentRepository
	vulns     *dao.VulnRepository
	inventory *dao.InventoryRepository
	projects  *projectsvc.Service
	ops       *opssvc.Service
	nowFn     func() time.Time
}

// NewService 构造服务。
func NewService(ops *opssvc.Service) *Service {
	if ops == nil {
		ops = opssvc.NewService()
	}
	return &Service{
		repo: dao.NewPatchRepository(), agents: dao.NewAgentRepository(), vulns: dao.NewVulnRepository(),
		inventory: dao.NewInventoryRepository(), projects: projectsvc.NewService(), ops: ops, nowFn: time.Now,
	}
}

func wrapDB(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return apperrors.NotFound("record not found")
	}
	return apperrors.WrapDB(err)
}

func opName(u *model.User) string {
	if u == nil {
		return ""
	}
	if strings.TrimSpace(u.DisplayName) != "" {
		return u.DisplayName
	}
	return u.Username
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ---- 选择器与授权 ----

// TargetSelector 补丁目标选择条件（与作业中心同构，独立定义避免跨域耦合）。
type TargetSelector struct {
	All            bool     `json:"all,omitempty"`
	AgentIDs       []uint64 `json:"agent_ids"`
	ClusterIDs     []uint64 `json:"cluster_ids"`
	OSFamily       string   `json:"os_family"`
	Arch           string   `json:"arch"`
	ExcludeOffline bool     `json:"exclude_offline"`
}

type targetInfo struct {
	Family, Arch, Version string
	Online                bool
	AgentID               uint64
	ResourceID            string
	Hostname              string
}

func (s *Service) offlineThreshold() time.Duration {
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.OfflineThresholdSec > 0 {
		return time.Duration(conf.GlobalConfig.Agent.OfflineThresholdSec) * time.Second
	}
	return 180 * time.Second
}

func (s *Service) resolveTargets(ctx context.Context, operator *model.User, projectID uint64,
	sel TargetSelector,
) ([]targetInfo, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list agents failed", err)
	}
	wanted := map[uint64]bool{}
	for _, id := range sel.AgentIDs {
		wanted[id] = true
	}
	clusters := map[uint64]bool{}
	for _, id := range sel.ClusterIDs {
		clusters[id] = true
	}
	now := s.nowFn().UTC()
	threshold := s.offlineThreshold()
	out := make([]targetInfo, 0, len(agents))
	for _, a := range agents {
		if len(wanted) > 0 && !wanted[a.ID] {
			continue
		}
		if len(clusters) > 0 && !clusters[a.ClusterID] {
			continue
		}
		if sel.OSFamily != "" && !strings.EqualFold(a.OSFamily, sel.OSFamily) {
			continue
		}
		if sel.Arch != "" && !strings.EqualFold(a.Arch, sel.Arch) {
			continue
		}
		if sel.ExcludeOffline {
			online := a.Status == model.AgentStatusAllowed && now.Sub(a.LastSeenAt) <= threshold
			if !online {
				continue
			}
		}
		out = append(out, targetInfo{AgentID: a.ID, ResourceID: a.AgentUUID, Hostname: a.Hostname,
			Family: a.OSFamily, Version: a.OSVersionID, Arch: a.Arch, Online: a.AgentInstalled && a.AgentUUID != "" && a.Status == model.AgentStatusAllowed && now.Sub(a.LastSeenAt) <= threshold})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
}

// ---- 补丁目录 ----

// CatalogInput 手工登记补丁目录条目。
type CatalogInput struct {
	AdvisoryID     string   `json:"advisory_id"`
	Title          string   `json:"title"`
	Kind           string   `json:"kind"`
	Severity       string   `json:"severity"`
	CVEIDs         []string `json:"cve_ids"`
	PackageName    string   `json:"package_name"`
	FixedVersion   string   `json:"fixed_version"`
	Arch           string   `json:"arch"`
	Distro         string   `json:"distro"`
	RebootRequired bool     `json:"reboot_required"`
}

func normalizeSeverity(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case model.PatchSeverityCritical, "IMPORTANT":
		return model.PatchSeverityCritical
	case model.PatchSeverityHigh:
		return model.PatchSeverityHigh
	case model.PatchSeverityMedium, "MODERATE":
		return model.PatchSeverityMedium
	case model.PatchSeverityLow:
		return model.PatchSeverityLow
	}
	return model.PatchSeverityUnknown
}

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

// SyncCatalog 从 open 漏洞发现重建补丁目录（幂等 upsert），返回条目数。
func (s *Service) SyncCatalog(ctx context.Context, operator *model.User, projectID uint64) (int, error) {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return 0, err
	}
	now := s.nowFn().UTC()
	seen := map[string]bool{}
	rows := make([]*model.PatchCatalog, 0)
	var cursor uint64
	for {
		findings, err := s.repo.CatalogFindings(ctx, projectID, cursor)
		if err != nil {
			return 0, apperrors.Wrap(apperrors.CodeDBError, "list vulnerabilities failed", err)
		}
		if len(findings) == 0 {
			break
		}
		for _, f := range findings {
			if strings.TrimSpace(f.FixedVersion) == "" || strings.TrimSpace(f.PackageName) == "" {
				continue
			}
			sev := normalizeSeverity(f.Severity)
			key := fmt.Sprintf("%s|%s|%s|%s|%s", f.VulnerabilityID, f.PackageName, f.FixedVersion, f.Arch, f.Ecosystem)
			if seen[key] {
				continue
			}
			seen[key] = true
			cves := make([]string, 0, 2)
			if strings.TrimSpace(f.CVEID) != "" {
				cves = append(cves, strings.TrimSpace(f.CVEID))
			}
			cveJSON, _ := json.Marshal(cves)
			rows = append(rows, &model.PatchCatalog{
				ProjectID: projectID, AdvisoryID: f.VulnerabilityID, Title: f.Summary,
				Kind: model.PatchKindSecurity, Severity: sev, CVEIDsJSON: string(cveJSON),
				PackageName: f.PackageName, FixedVersion: f.FixedVersion, Arch: f.Arch,
				Distro: f.Ecosystem, Source: model.PatchSourceVuln, CreatedAt: now, UpdatedAt: now,
			})
		}
		cursor = findings[len(findings)-1].ID
	}
	s.enrichCatalogRepos(ctx, projectID, rows)
	if err := s.repo.UpsertCatalog(ctx, rows); err != nil {
		return 0, apperrors.Wrap(apperrors.CodeDBError, "upsert patch catalog failed", err)
	}
	return len(rows), nil
}

// enrichCatalogRepos 尝试把漏洞目录条目与私有仓库中的可用安装包关联：
// 若项目内某个已发布的 rpm/deb 仓库已包含满足 fixed_version 的包（version-release >= fixed），
// 记录 repo_id / repo_revision_id，供治理计划确认补丁来源可达。
// 找不到来源不报错（条目保留 RepoID=0，由外部源兜底）。
func (s *Service) enrichCatalogRepos(ctx context.Context, projectID uint64, rows []*model.PatchCatalog) {
	if len(rows) == 0 {
		return
	}
	source := dao.NewRepositoryRepository()
	var repos []*model.Repository
	for page := 1; ; page++ {
		batch, total, err := source.ListByProject(ctx, projectID, page, 200, "", "")
		if err != nil {
			return
		}
		repos = append(repos, batch...)
		if len(batch) == 0 || int64(len(repos)) >= total {
			break
		}
	}
	pkgRepo := dao.NewPackageRepository()
	revRepo := dao.NewRevisionRepository()
	for _, repo := range repos {
		if repo.Status != "enabled" || repo.PackageFormat != "rpm" && repo.PackageFormat != "deb" {
			continue
		}
		pkgs, perr := pkgRepo.ListAll(ctx, repo.ID)
		if perr != nil || len(pkgs) == 0 {
			continue
		}
		var revID uint64
		if rev, rerr := revRepo.Latest(ctx, repo.ID); rerr == nil && rev != nil && rev.Status == "published" {
			revID = rev.ID
		} else {
			continue
		}
		byPackage := make(map[string][]*model.RepositoryPackage)
		for _, pkg := range pkgs {
			if pkg != nil {
				k := strings.ToLower(pkg.Name)
				byPackage[k] = append(byPackage[k], pkg)
			}
		}
		for _, row := range rows {
			if row.RepoID != 0 {
				continue
			}
			if repoContainsFix(repo, byPackage[strings.ToLower(row.PackageName)], row) {
				row.RepoID = repo.ID
				row.RepoRevisionID = revID
			}
		}
	}
}

// repoContainsFix 按包格式验证仓库包版本是否达到修复要求。
func repoContainsFix(repo *model.Repository, pkgs []*model.RepositoryPackage, row *model.PatchCatalog) bool {
	for _, pkg := range pkgs {
		if pkg == nil || !strings.EqualFold(pkg.Name, row.PackageName) {
			continue
		}
		if pkg.Arch != "" && pkg.Arch != "noarch" && row.Arch != "" && pkg.Arch != row.Arch {
			continue
		}
		candidate := strings.TrimSpace(pkg.Version)
		if pkg.Release != "" {
			candidate += "-" + pkg.Release
		}
		if candidate == "" {
			continue
		}
		distro, _, _ := strings.Cut(row.Distro, ":")
		if isDebFamily(distro) && repo.PackageFormat != "deb" || isRPMFamily(distro) && repo.PackageFormat != "rpm" {
			continue
		}
		if repo.PackageFormat == "deb" {
			distro = "debian"
		}
		if compare(distro, row.FixedVersion, candidate) <= 0 {
			return true
		}
	}
	return false
}

// CreateCatalogEntry 手工登记补丁目录条目。
func (s *Service) CreateCatalogEntry(ctx context.Context, operator *model.User, projectID uint64,
	in CatalogInput,
) (*model.PatchCatalog, error) {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.PackageName)
	ver := strings.TrimSpace(in.FixedVersion)
	if !packagePattern.MatchString(name) || !versionPattern.MatchString(ver) {
		return nil, apperrors.BadRequest("package_name and fixed_version are required")
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = model.PatchKindSecurity
	}
	switch kind {
	case model.PatchKindSecurity, model.PatchKindBugfix, model.PatchKindEnhancement:
	default:
		return nil, apperrors.BadRequest("kind must be security, bugfix or enhancement")
	}
	sev := normalizeSeverity(in.Severity)
	advisory := strings.TrimSpace(in.AdvisoryID)
	if advisory == "" {
		advisory = "manual:" + sha256Hex(name + "|" + ver + "|" + in.Arch + "|" + in.Distro)[:24]
	}
	cves := in.CVEIDs
	if cves == nil {
		cves = []string{}
	}
	cveJSON, _ := json.Marshal(cves)
	now := s.nowFn().UTC()
	row := &model.PatchCatalog{ProjectID: projectID, AdvisoryID: advisory, Title: strings.TrimSpace(in.Title),
		Kind: kind, Severity: sev, CVEIDsJSON: string(cveJSON), PackageName: name, FixedVersion: ver,
		Arch: strings.TrimSpace(in.Arch), Distro: strings.TrimSpace(in.Distro), RebootRequired: in.RebootRequired,
		Source: model.PatchSourceManual, CreatedAt: now, UpdatedAt: now}
	if err := s.repo.UpsertCatalog(ctx, []*model.PatchCatalog{row}); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save patch catalog failed", err)
	}
	return row, nil
}

func (s *Service) ListCatalog(ctx context.Context, operator *model.User, projectID uint64,
	severity, keyword string, page, pageSize int,
) ([]*model.PatchCatalog, int64, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, err
	}
	rows, total, err := s.repo.ListCatalog(ctx, projectID, strings.ToUpper(strings.TrimSpace(severity)),
		strings.TrimSpace(keyword), page, pageSize)
	if err != nil {
		return nil, 0, apperrors.WrapDB(err)
	}
	return rows, total, nil
}

// ---- 基线 ----

// BaselineRules 补丁基线规则。
type BaselineRules struct {
	MinSeverity     string   `json:"min_severity"`
	IncludeCVEs     []string `json:"include_cves"`
	ExcludePackages []string `json:"exclude_packages"`
}

// BaselineInput 创建基线入参。
type BaselineInput struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Selector    TargetSelector `json:"selector"`
	Rules       BaselineRules  `json:"rules"`
}

func normalizeRules(in BaselineRules) BaselineRules {
	out := in
	out.MinSeverity = normalizeSeverity(in.MinSeverity)
	if out.MinSeverity == model.PatchSeverityUnknown {
		out.MinSeverity = defaultMinSeverity
	}
	return out
}

func rulesAllow(rules BaselineRules, f *model.VulnerabilityFinding) bool {
	if severityRank(f.Severity) < severityRank(rules.MinSeverity) {
		return false
	}
	for _, pkg := range rules.ExcludePackages {
		if strings.EqualFold(strings.TrimSpace(pkg), f.PackageName) {
			return false
		}
	}
	if len(rules.IncludeCVEs) > 0 {
		matched := false
		var aliases []string
		_ = json.Unmarshal([]byte(f.AliasesJSON), &aliases)
		aliases = append(aliases, f.CVEID, f.VulnerabilityID)
		for _, cve := range rules.IncludeCVEs {
			for _, alias := range aliases {
				if strings.TrimSpace(cve) != "" && strings.EqualFold(strings.TrimSpace(cve), alias) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (s *Service) CreateBaseline(ctx context.Context, operator *model.User, projectID uint64, in BaselineInput) (*model.PatchBaseline, error) {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	rules := normalizeRules(in.Rules)
	if rules.MinSeverity == "" {
		rules.MinSeverity = defaultMinSeverity
	}
	selJSON, _ := json.Marshal(in.Selector)
	rulesJSON, _ := json.Marshal(rules)
	now := s.nowFn().UTC()
	row := &model.PatchBaseline{ProjectID: projectID, Name: name, Description: strings.TrimSpace(in.Description),
		TargetSelectorJSON: string(selJSON), RulesJSON: string(rulesJSON), CreatedBy: operator.ID,
		CreatedName: opName(operator), CreatedAt: now, UpdatedAt: now}
	if err := s.repo.CreateBaseline(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create patch baseline failed", err)
	}
	return row, nil
}

func (s *Service) loadBaseline(ctx context.Context, projectID, baselineID uint64) (*model.PatchBaseline, error) {
	b, err := s.repo.GetBaseline(ctx, baselineID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("patch baseline not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load patch baseline failed", err)
	}
	if b.ProjectID != projectID {
		return nil, apperrors.Forbidden("patch baseline does not belong to this project")
	}
	return b, nil
}

func (s *Service) ListBaselines(ctx context.Context, operator *model.User, projectID uint64) ([]*model.PatchBaseline, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListBaselines(ctx, projectID)
	for _, r := range rows {
		if json.Valid([]byte(r.RulesJSON)) {
			r.Rules = json.RawMessage(r.RulesJSON)
		}
		if json.Valid([]byte(r.TargetSelectorJSON)) {
			r.Selector = json.RawMessage(r.TargetSelectorJSON)
		}
	}
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return rows, nil
}

func (s *Service) DeleteBaseline(ctx context.Context, operator *model.User, projectID, baselineID uint64) error {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	return s.repo.DeleteBaseline(ctx, projectID, baselineID)
}

// ---- 评估 ----

// missingPatch 缺失补丁（评估与计划共用）。
type missingPatch struct {
	Findings   []uint64 `json:"finding_ids,omitempty"`
	PatchID    uint64   `json:"patch_id,omitempty"`
	Reboot     bool     `json:"reboot_required,omitempty"`
	Package    string   `json:"package"`
	Installed  string   `json:"installed_version,omitempty"`
	Fixed      string   `json:"fixed_version"`
	Severity   string   `json:"severity"`
	CVE        string   `json:"cve,omitempty"`
	AdvisoryID string   `json:"advisory_id,omitempty"`
}

func parseBaselineRules(b *model.PatchBaseline) BaselineRules {
	var rules BaselineRules
	if strings.TrimSpace(b.RulesJSON) != "" {
		_ = json.Unmarshal([]byte(b.RulesJSON), &rules)
	}
	return normalizeRules(rules)
}

func parseBaselineSelector(b *model.PatchBaseline) TargetSelector {
	var sel TargetSelector
	if strings.TrimSpace(b.TargetSelectorJSON) != "" {
		_ = json.Unmarshal([]byte(b.TargetSelectorJSON), &sel)
	}
	return sel
}

// Assess 执行一次基线评估并落库。
func (s *Service) Assess(ctx context.Context, operator *model.User, projectID, baselineID uint64, trigger string) (*model.PatchAssessmentRun, error) {
	return s.assess(ctx, operator, projectID, baselineID, trigger, 0, nil)
}
func (s *Service) assess(ctx context.Context, operator *model.User, projectID, baselineID uint64, trigger string, planID uint64, pinned []*model.PatchPlanTarget) (*model.PatchAssessmentRun, error) {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	baseline, err := s.loadBaseline(ctx, projectID, baselineID)
	if err != nil {
		return nil, err
	}
	targets, err := s.resolveTargets(ctx, operator, projectID, parseBaselineSelector(baseline))
	if err != nil {
		return nil, err
	}
	byAgent := map[uint64][]missingPatch{}
	if planID > 0 {
		available := map[uint64]targetInfo{}
		for _, t := range targets {
			available[t.AgentID] = t
		}
		targets = nil
		for _, row := range pinned {
			t, ok := available[row.AgentID]
			if !ok || t.ResourceID != row.ResourceID {
				t = targetInfo{AgentID: row.AgentID, ResourceID: row.ResourceID, Hostname: row.Hostname}
			}
			var ms []missingPatch
			if err := json.Unmarshal([]byte(row.PackagesJSON), &ms); err != nil {
				return nil, err
			}
			targets = append(targets, t)
			byAgent[row.AgentID] = ms
		}
	}
	if trigger == "" {
		trigger = "manual"
	}
	rules := parseBaselineRules(baseline)
	now := s.nowFn().UTC()
	run := &model.PatchAssessmentRun{PlanID: planID, ProjectID: projectID, BaselineID: baseline.ID, Trigger: trigger,
		Status: model.PatchRunRunning, AgentsTotal: len(targets), StartedAt: now}
	assessments := make([]*model.PatchAssessment, 0, len(targets))
	itemsBy := make([][]*model.PatchAssessmentItem, 0, len(targets))
	scanned, nonCompliant := 0, 0
	for _, t := range targets {
		eval, merr := s.evaluate(ctx, projectID, t, rules, byAgent[t.AgentID], nil)
		missing, known := eval.missing, eval.reason == ""
		if merr != nil {
			return nil, merr
		}
		row := &model.PatchAssessment{RunID: 0, ProjectID: projectID, BaselineID: baseline.ID, AgentID: t.AgentID,
			ResourceID: t.ResourceID, Hostname: t.Hostname, ComplianceStatus: model.PatchAssessmentUnknown,
			EvidenceID:  "patch-assess-" + sha256Hex(fmt.Sprintf("%d|%d|%v|%d|%d", baseline.ID, t.AgentID, missing, now.UnixNano(), planID))[:24],
			EvaluatedAt: now}
		items := eval.items
		row.MissingCount = len(missing)
		for _, m := range missing {
			if m.Severity == model.PatchSeverityCritical {
				row.CriticalCount++
			}
			if m.Reboot {
				row.PendingRebootCount++
			}
		}
		quality, reason := "valid", eval.reason
		if known {
			scanned++
			row.ComplianceStatus = model.PatchAssessmentCompliant
			if len(missing) > 0 {
				row.ComplianceStatus = model.PatchAssessmentNonCompliant
				nonCompliant++
			}
		} else {
			quality = "stale"
		}
		row.EvidenceKind = "patch.compliance"
		row.EvidenceQuality = quality
		row.EvidenceReason = reason
		ev := map[string]any{
			"evidence_id": row.EvidenceID, "resource_id": t.ResourceID, "source": "manage-service",
			"kind": "patch.compliance", "observed_at": now.UTC().Format(time.RFC3339), "window": "current",
			"quality": quality, "reason": reason, "unit": "missing_patches",
		}
		if known {
			ev["value"] = row.MissingCount
		}
		if raw, jerr := json.Marshal(ev); jerr == nil {
			row.EvidenceJSON = string(raw)
		}
		assessments = append(assessments, row)
		itemsBy = append(itemsBy, items)
	}
	run.AgentsScanned = scanned
	run.AgentsFailed = len(targets) - scanned
	run.AgentsNonCompliant = nonCompliant
	run.FinishedAt = &now
	switch {
	case len(targets) == 0:
		run.Status = model.PatchRunFailed
		run.Message = "no targets matched the baseline selector"
	case scanned == len(targets):
		run.Status = model.PatchRunSucceeded
	case scanned > 0:
		run.Status = model.PatchRunPartial
		run.Message = "some hosts lack sufficient evidence and were marked unknown"
	default:
		run.Status = model.PatchRunFailed
		run.Message = "no host had sufficient current evidence"
	}
	run.EvidenceID = "patch-run-" + sha256Hex(fmt.Sprintf("%d|%d|%v|%v|%d|%d", baseline.ID, len(targets), scanned, nonCompliant, now.UnixNano(), planID))[:24]
	if err := s.repo.CreateAssessmentRun(ctx, run, assessments, itemsBy); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save patch assessment failed", err)
	}
	return run, nil
}

func (s *Service) ListAssessmentRuns(ctx context.Context, operator *model.User, projectID, baselineID uint64, limit int) ([]*model.PatchAssessmentRun, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListAssessmentRuns(ctx, projectID, baselineID, limit)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return rows, nil
}

// AssessmentDetail 一次评估的汇总与逐主机结论。
type AssessmentDetail struct {
	Run         *model.PatchAssessmentRun `json:"run"`
	Assessments []*model.PatchAssessment  `json:"assessments"`
}

func (s *Service) GetAssessmentDetail(ctx context.Context, operator *model.User, projectID, runID uint64) (*AssessmentDetail, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	run, err := s.repo.GetAssessmentRun(ctx, runID)
	if err != nil {
		return nil, wrapDB(err)
	}
	if run.ProjectID != projectID {
		return nil, apperrors.Forbidden("patch assessment does not belong to this project")
	}
	rows, err := s.repo.ListAssessments(ctx, runID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return &AssessmentDetail{Run: run, Assessments: rows}, nil
}

func (s *Service) ListAssessmentItems(ctx context.Context, operator *model.User, projectID, runID, assessmentID uint64) ([]*model.PatchAssessmentItem, error) {
	detail, err := s.GetAssessmentDetail(ctx, operator, projectID, runID)
	if err != nil {
		return nil, err
	}
	found := false
	for _, a := range detail.Assessments {
		if a.ID == assessmentID {
			found = true
			break
		}
	}
	if !found {
		return nil, apperrors.NotFound("patch assessment not found in run")
	}
	rows, err := s.repo.ListAssessmentItems(ctx, assessmentID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return rows, nil
}

// ---- 治理计划 ----

// PlanPolicy 治理执行策略。
type PlanPolicy struct {
	WindowStart string `json:"window_start"`
	WindowEnd   string `json:"window_end"`
	BatchSize   int    `json:"batch_size"`
	MaxFailures int    `json:"max_failures"`
	AutoReboot  bool   `json:"auto_reboot"`
}

// PlanInput 创建治理计划入参。
type PlanInput struct {
	retryOf      uint64
	retryTargets map[uint64]*model.PatchPlanTarget
	FindingIDs   []uint64       `json:"finding_ids,omitempty"`
	Name         string         `json:"name"`
	BaselineID   uint64         `json:"baseline_id"`
	Selector     TargetSelector `json:"selector"`
	Policy       PlanPolicy     `json:"policy"`
	// Origin 计划来源：空 = manual；remediation = 来自待修复清单/诊断联动。
	Origin string `json:"origin"`
	// EvidenceRefs 关联证据引用（evidence_id 列表，可被 AI 诊断引用）。
	EvidenceRefs []string `json:"evidence_refs"`
}

func validClock(v string) bool {
	_, err := time.Parse("15:04", strings.TrimSpace(v))
	return err == nil && len(v) == 5
}

func normalizePolicy(in PlanPolicy) (PlanPolicy, error) {
	out := in
	out.WindowStart = strings.TrimSpace(in.WindowStart)
	out.WindowEnd = strings.TrimSpace(in.WindowEnd)
	if (out.WindowStart == "") != (out.WindowEnd == "") {
		return out, apperrors.BadRequest("window_start and window_end must be set together")
	}
	if out.WindowStart != "" && (!validClock(out.WindowStart) || !validClock(out.WindowEnd)) {
		return out, apperrors.BadRequest("window_start and window_end must be HH:MM")
	}
	if out.WindowStart != "" && out.WindowStart == out.WindowEnd {
		return out, apperrors.BadRequest("empty execution window")
	}
	if out.AutoReboot {
		return out, apperrors.BadRequest("reboot requires a separate patch.reboot approval")
	}
	if out.BatchSize < 0 {
		return out, apperrors.BadRequest("batch_size cannot be negative")
	}
	if out.BatchSize == 0 {
		out.BatchSize = defaultBatchSize
	}
	if out.BatchSize > 500 {
		return out, apperrors.BadRequest("batch_size must be <= 500")
	}
	if out.MaxFailures < 0 {
		return out, apperrors.BadRequest("max_failures must be >= 0")
	}
	return out, nil
}

func policyWithinWindow(p PlanPolicy, now time.Time) bool {
	if p.WindowStart == "" || p.WindowEnd == "" {
		return true
	}
	clock := now.UTC().Format("15:04")
	if p.WindowStart <= p.WindowEnd {
		return clock >= p.WindowStart && clock < p.WindowEnd
	}
	return clock >= p.WindowStart || clock < p.WindowEnd // 跨零点窗口
}

// CreatePlan 创建治理计划：按基线规则计算每主机缺失清单并固化目标快照。
func (s *Service) CreatePlan(ctx context.Context, operator *model.User, projectID uint64, in PlanInput) (*model.PatchPlan, error) {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	baseline, err := s.loadBaseline(ctx, projectID, in.BaselineID)
	if err != nil {
		return nil, err
	}
	policy, err := normalizePolicy(in.Policy)
	if err != nil {
		return nil, err
	}
	if !in.Selector.All && len(in.Selector.AgentIDs) == 0 && len(in.Selector.ClusterIDs) == 0 && in.Selector.OSFamily == "" && in.Selector.Arch == "" {
		return nil, apperrors.BadRequest("explicit targets or all=true required")
	}
	if !json.Valid([]byte(baseline.TargetSelectorJSON)) || !json.Valid([]byte(baseline.RulesJSON)) {
		return nil, apperrors.BadRequest("invalid baseline")
	}
	allowed, err := s.resolveTargets(ctx, operator, projectID, parseBaselineSelector(baseline))
	if err != nil {
		return nil, err
	}
	scope := map[uint64]bool{}
	for _, t := range allowed {
		scope[t.AgentID] = true
	}
	targets, err := s.resolveTargets(ctx, operator, projectID, in.Selector)
	if err != nil {
		return nil, err
	}
	matched := map[uint64]bool{}
	selected := targets[:0]
	for _, t := range targets {
		if scope[t.AgentID] {
			selected = append(selected, t)
			matched[t.AgentID] = true
		}
	}
	for _, id := range in.Selector.AgentIDs {
		if !matched[id] {
			return nil, apperrors.BadRequest("agent outside project or baseline scope")
		}
	}
	targets = selected
	if len(targets) == 0 {
		return nil, apperrors.BadRequest("no targets matched the baseline and selector")
	}
	rules := parseBaselineRules(baseline)
	now := s.nowFn().UTC()
	origin := strings.ToLower(strings.TrimSpace(in.Origin))
	if origin == "" {
		origin = "manual"
	}
	evidenceJSON := ""
	if len(in.EvidenceRefs) > 0 {
		if raw, jerr := json.Marshal(in.EvidenceRefs); jerr == nil {
			evidenceJSON = string(raw)
		}
	}
	plan := &model.PatchPlan{RetryOf: in.retryOf, ProjectID: projectID, Name: name, BaselineID: baseline.ID, Status: model.PatchPlanDraft,
		Origin: origin, EvidenceRefsJSON: evidenceJSON,
		CreatedBy: operator.ID, CreatedName: opName(operator), CreatedAt: now, UpdatedAt: now}
	targetRows := make([]*model.PatchPlanTarget, 0, len(targets))
	missingTotal, criticalTotal := 0, 0
	selectedFindings := map[uint64]bool{}
	for _, id := range in.FindingIDs {
		if id == 0 || selectedFindings[id] {
			return nil, apperrors.BadRequest("invalid or duplicate finding")
		}
		selectedFindings[id] = true
	}
	found := map[uint64]bool{}
	for _, t := range targets {
		eval, merr := s.evaluate(ctx, projectID, t, rules, nil, selectedFindings)
		missing := eval.missing
		if merr != nil {
			return nil, merr
		}
		if eval.reason != "" {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %d: %s", t.AgentID, eval.reason))
		}
		if in.retryOf != 0 {
			missing, merr = retrySubset(in.retryTargets[t.AgentID], t, eval)
			if merr != nil {
				return nil, merr
			}
		}
		if len(missing) > 200 {
			return nil, apperrors.BadRequest("more than 200 packages on one target")
		}
		if len(missing) == 0 {
			continue
		}
		for _, m := range missing {
			for _, id := range m.Findings {
				found[id] = true
			}
			if !validPin(t.Family, m.Package, m.Fixed) {
				return nil, apperrors.BadRequest("exact version including RPM release required for " + m.Package)
			}
			missingTotal++
			if m.Severity == model.PatchSeverityCritical {
				criticalTotal++
			}
		}
		packagesJSON, _ := json.Marshal(missing)
		targetRows = append(targetRows, &model.PatchPlanTarget{PlanID: 0, AgentID: t.AgentID,
			ResourceID: t.ResourceID, Hostname: t.Hostname, Family: t.Family, Arch: t.Arch, PackagesJSON: string(packagesJSON),
			Stage: model.PatchStageWaiting, UpdatedAt: now})
	}
	if len(selectedFindings) > 0 && len(found) != len(selectedFindings) {
		return nil, apperrors.BadRequest("some findings are unavailable, outside scope or already satisfied")
	}
	if in.retryOf == 0 && origin == "remediation" && len(targetRows) != len(targets) {
		return nil, apperrors.BadRequest("each selected host must have a matching finding")
	}
	if len(targetRows) == 0 {
		return nil, apperrors.BadRequest("no missing patches were found for the selected targets")
	}
	plan.TargetHash, plan.PatchesHash = planHashes(targetRows)
	selJSON, _ := json.Marshal(in.Selector)
	policyJSON, _ := json.Marshal(policy)
	plan.TargetSelectorJSON = string(selJSON)
	plan.PolicyJSON = string(policyJSON)
	risk, _ := json.Marshal(map[string]any{
		"target_total": len(targetRows), "missing_total": missingTotal, "critical_total": criticalTotal,
	})
	plan.RiskSnapshotJSON = string(risk)
	if err := s.repo.CreatePlan(ctx, plan, targetRows); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create patch plan failed", err)
	}
	return plan, nil
}

// PlanView 治理计划详情。
type PlanView struct {
	*model.PatchPlan
	Targets      []*model.PatchPlanTarget `json:"targets"`
	Policy       PlanPolicy               `json:"policy"`
	Risk         map[string]any           `json:"risk"`
	EvidenceRefs []string                 `json:"evidence_refs,omitempty"`
}

func planBinding(plan *model.PatchPlan) (json.RawMessage, error) {
	policy := PlanPolicy{}
	if strings.TrimSpace(plan.PolicyJSON) != "" {
		if err := json.Unmarshal([]byte(plan.PolicyJSON), &policy); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(map[string]any{
		"plan_id": plan.ID, "retry_of": plan.RetryOf, "baseline_id": plan.BaselineID, "origin": plan.Origin, "evidence": plan.EvidenceRefsJSON,
		"target_hash": plan.TargetHash, "patches_hash": plan.PatchesHash, "policy": policy,
	})
	return raw, err
}

func (s *Service) loadPlan(ctx context.Context, projectID, planID uint64) (*model.PatchPlan, error) {
	plan, err := s.repo.GetPlan(ctx, planID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("patch plan not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load patch plan failed", err)
	}
	if plan.ProjectID != projectID {
		return nil, apperrors.Forbidden("patch plan does not belong to this project")
	}
	return plan, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// GetPlan 只读取固化的目标与证据。推进由调度器或显式对账完成。
func (s *Service) GetPlan(ctx context.Context, operator *model.User, projectID, planID uint64) (*PlanView, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	plan, err := s.loadPlan(ctx, projectID, planID)
	if err != nil {
		return nil, err
	}
	targets, err := s.repo.ListPlanTargets(ctx, plan.ID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	ids := make([]uint64, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, t.AgentID)
	}
	live, err := s.agents.GetByIDs(ctx, ids)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	for _, t := range targets {
		if a := live[t.AgentID]; a != nil && a.ProjectID == projectID && a.AgentUUID == t.ResourceID {
			t.Capabilities = a.Workflows()
		}
		if json.Valid([]byte(t.PackagesJSON)) {
			t.Packages = json.RawMessage(t.PackagesJSON)
		}
		if json.Valid([]byte(t.ResultJSON)) {
			t.Proof = json.RawMessage(t.ResultJSON)
		}
	}
	if retryable(plan) {
		failed, err := s.repo.FailedInstallReceipts(ctx, plan)
		if err != nil {
			return nil, apperrors.WrapDB(err)
		}
		for _, t := range targets {
			if at, ok := failed[t.AgentID]; ok && t.Stage == model.PatchStageFailed && t.RebootOpsTaskID == 0 && t.InstalledAt == nil {
				t.FailedReceiptAt = &at
			}
		}
	}
	view := &PlanView{PatchPlan: plan, Targets: targets}
	if strings.TrimSpace(plan.EvidenceRefsJSON) != "" {
		_ = json.Unmarshal([]byte(plan.EvidenceRefsJSON), &view.EvidenceRefs)
	}
	if strings.TrimSpace(plan.PolicyJSON) != "" {
		_ = json.Unmarshal([]byte(plan.PolicyJSON), &view.Policy)
	}
	if strings.TrimSpace(plan.RiskSnapshotJSON) != "" {
		_ = json.Unmarshal([]byte(plan.RiskSnapshotJSON), &view.Risk)
	}
	return view, nil
}

func (s *Service) ListPlans(ctx context.Context, operator *model.User, projectID uint64, status string, page, pageSize int) ([]*model.PatchPlan, int64, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, err
	}
	rows, total, err := s.repo.ListPlans(ctx, projectID, strings.ToLower(strings.TrimSpace(status)), page, pageSize)
	if err != nil {
		return nil, 0, apperrors.WrapDB(err)
	}
	return rows, total, nil
}

// ---- 调度 ----

func (s *Service) CreateSchedule(ctx context.Context, operator *model.User, projectID uint64, baselineID uint64, cron, timezone string) (*model.PatchSchedule, error) {
	return s.ScheduleAssessment(ctx, operator, projectID, baselineID, cron, timezone, false)
}
func (s *Service) ScheduleAssessment(ctx context.Context, operator *model.User, projectID, baselineID uint64, cron, timezone string, notify bool) (*model.PatchSchedule, error) {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cron) == "" {
		return nil, apperrors.BadRequest("cron is required")
	}
	if _, err := s.loadBaseline(ctx, projectID, baselineID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(timezone) == "" {
		timezone = "UTC"
	}
	now := s.nowFn().UTC()
	spec, err := cronx.Parse(cron)
	if err != nil {
		return nil, apperrors.BadRequest("invalid cron expression")
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, apperrors.BadRequest("invalid timezone")
	}
	next := spec.Next(now.In(loc)).UTC()
	if next.IsZero() {
		return nil, apperrors.BadRequest("cron has no upcoming occurrence")
	}
	row := &model.PatchSchedule{Notify: notify, CreatedBy: operator.ID, NextRunAt: &next, ProjectID: projectID, BaselineID: baselineID, Cron: strings.TrimSpace(cron),
		Timezone: timezone, Enabled: true, CreatedAt: now, UpdatedAt: now}
	if err := s.repo.CreateSchedule(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create patch schedule failed", err)
	}
	return row, nil
}

func (s *Service) ListSchedules(ctx context.Context, operator *model.User, projectID uint64) ([]*model.PatchSchedule, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListSchedules(ctx, projectID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return rows, nil
}

func (s *Service) DeleteSchedule(ctx context.Context, operator *model.User, projectID, scheduleID uint64) error {
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	return s.repo.DeleteSchedule(ctx, projectID, scheduleID)
}

func isRPMFamily(family string) bool {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "rhel", "centos", "opencloudos", "rocky", "almalinux", "alma", "kylin", "fedora", "anolis", "openeuler", "anolisos":
		return true
	}
	return false
}

// isDebFamily 判断是否 dpkg 系发行版（安装后版本比较口径）。
func isDebFamily(family string) bool {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "ubuntu", "debian", "uos", "deepin", "linuxmint", "kali", "raspbian":
		return true
	}
	return false
}
