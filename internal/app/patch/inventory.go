package patch

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	vulnsvc "github.com/tuxbuddy/manage-service/internal/app/vuln"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

var packagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
var versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+~-]{0,127}$`)

const inventoryTTL = 24 * time.Hour

func compare(family, a, b string) int {
	if isDebFamily(family) {
		return vulnsvc.DPKGVersionCmp(a, b)
	}
	// RPM compares the epoch numerically before version and release.
	split := func(v string) (int64, string) {
		if epoch, tail, ok := strings.Cut(v, ":"); ok {
			if n, err := strconv.ParseInt(epoch, 10, 64); err == nil {
				return n, tail
			}
		}
		return 0, v
	}
	ea, va := split(a)
	eb, vb := split(b)
	if ea > eb {
		return 1
	}
	if ea < eb {
		return -1
	}
	return vulnsvc.RPMVersionCmp(va, vb)
}
func packageVersion(p *model.InstancePackage) string {
	v := p.Version
	if p.Release != "" {
		v += "-" + p.Release
	}
	if p.Source == "rpm" {
		v = strings.TrimPrefix(v, "0:")
	}
	return v
}
func validPin(family, name, version string) bool {
	if !packagePattern.MatchString(name) || !versionPattern.MatchString(version) {
		return false
	}
	if isRPMFamily(family) {
		_, release, ok := strings.Cut(version, "-")
		return ok && release != ""
	}
	return isDebFamily(family)
}

type evaluation struct {
	oldest  time.Time
	missing []missingPatch
	items   []*model.PatchAssessmentItem
	reason  string
}

func (e *evaluation) unknown(reason string) {
	if e.reason == "" {
		e.reason = reason
	}
}
func (s *Service) evaluate(ctx context.Context, project uint64, t targetInfo, rules BaselineRules, pins []missingPatch, selected map[uint64]bool) (evaluation, error) {
	var result evaluation
	now := s.nowFn().UTC()
	if !t.Online || (!isDebFamily(t.Family) && !isRPMFamily(t.Family)) {
		result.unknown("agent offline, not installed or unsupported OS")
		return result, nil
	}
	pkgs, err := s.inventory.ListPackages(ctx, t.AgentID, "")
	if err != nil {
		return result, apperrors.WrapDB(err)
	}
	if len(pkgs) == 0 || len(pkgs) >= 10000 {
		result.unknown("missing or truncated inventory")
		return result, nil
	}
	installed := map[string][]*model.InstancePackage{}
	for _, p := range pkgs {
		if p.CollectedAt.IsZero() || now.Sub(p.CollectedAt) > inventoryTTL || p.CollectedAt.After(now.Add(time.Minute)) {
			result.unknown("inventory is stale")
			return result, nil
		}
		if result.oldest.IsZero() || p.CollectedAt.Before(result.oldest) {
			result.oldest = p.CollectedAt
		}
		installed[p.Name] = append(installed[p.Name], p)
	}
	fs, catalog, err := s.repo.EvaluationInputs(ctx, project, t.AgentID)
	if err != nil {
		return result, apperrors.WrapDB(err)
	}
	required := map[string]missingPatch{}
	add := func(m missingPatch, arch string, requiredHost bool) {
		candidates := installed[m.Package]
		if len(candidates) == 0 && !requiredHost {
			return
		}
		if len(candidates) != 1 || (arch != "" && candidates[0].Arch != "" && !strings.EqualFold(arch, candidates[0].Arch)) {
			result.unknown("missing or ambiguous installed package: " + m.Package)
			result.items = append(result.items, &model.PatchAssessmentItem{PackageName: m.Package, AdvisoryID: m.AdvisoryID, RequiredVersion: m.Fixed, Status: model.PatchItemUnknown, Reason: "package identity not confirmed"})
			return
		}
		p := candidates[0]
		m.Installed = packageVersion(p)
		if !packagePattern.MatchString(m.Package) || !versionPattern.MatchString(m.Installed) || !versionPattern.MatchString(m.Fixed) {
			result.unknown("missing or invalid installed/fixed version for " + m.Package)
			result.items = append(result.items, &model.PatchAssessmentItem{PackageName: m.Package, AdvisoryID: m.AdvisoryID, RequiredVersion: m.Fixed, InstalledVersion: m.Installed, Status: model.PatchItemUnknown, Reason: "invalid or unavailable version"})
			return
		}
		meets := compare(t.Family, m.Installed, m.Fixed) >= 0
		item := &model.PatchAssessmentItem{PatchID: m.PatchID, PackageName: m.Package, AdvisoryID: m.AdvisoryID, RequiredVersion: m.Fixed, InstalledVersion: m.Installed, Satisfied: meets, Status: model.PatchItemMissing, Reason: "installed version is below the fixed version"}
		if meets {
			item.Status = model.PatchItemSatisfied
			item.Reason = "installed version meets or exceeds the fixed version"
		}
		result.items = append(result.items, item)
		if meets {
			return
		}
		m.Reboot = m.Reboot || m.Package == "kernel" || strings.HasPrefix(m.Package, "kernel-core") || strings.HasPrefix(m.Package, "linux-image-")
		if previous, ok := required[m.Package]; ok {
			if compare(t.Family, previous.Fixed, m.Fixed) > 0 {
				m, previous = previous, m
			}
			if severityRank(previous.Severity) > severityRank(m.Severity) {
				m.Severity = previous.Severity
			}
			m.Reboot = m.Reboot || previous.Reboot
			m.Findings = append(m.Findings, previous.Findings...)
			sort.Slice(m.Findings, func(i, j int) bool { return m.Findings[i] < m.Findings[j] })
		}
		required[m.Package] = m
	}
	seen := map[string]bool{}
	for _, f := range fs {
		if len(selected) > 0 && !selected[f.ID] || !rulesAllow(rules, f) {
			continue
		}
		add(missingPatch{Findings: []uint64{f.ID}, Package: f.PackageName, Fixed: f.FixedVersion, Severity: normalizeSeverity(f.Severity), CVE: f.CVEID, AdvisoryID: f.VulnerabilityID}, f.Arch, true)
		seen[f.PackageName+"@"+f.FixedVersion] = true
	}
	for _, row := range catalog {
		if len(selected) > 0 {
			continue
		}
		if row.Distro != "" && !strings.EqualFold(row.Distro, t.Family) && !strings.EqualFold(row.Distro, t.Family+":"+t.Version) {
			continue
		}
		if row.Arch != "" && row.Arch != "noarch" && row.Arch != "all" && !strings.EqualFold(t.Arch, row.Arch) {
			continue
		}
		if !rulesAllow(rules, &model.VulnerabilityFinding{PackageName: row.PackageName, FixedVersion: row.FixedVersion, Severity: row.Severity, AliasesJSON: row.CVEIDsJSON}) {
			continue
		}
		add(missingPatch{Package: row.PackageName, Fixed: row.FixedVersion, Severity: row.Severity, AdvisoryID: row.AdvisoryID, Reboot: row.RebootRequired, PatchID: row.ID}, row.Arch, false)
		seen[row.PackageName+"@"+row.FixedVersion] = true
	}
	// Preserve an assessment item for each approved pin even when the scanner
	// has already closed a finding following the install.
	for _, m := range pins {
		if !seen[m.Package+"@"+m.Fixed] {
			add(m, "", true)
		}
	}
	for _, m := range required {
		result.missing = append(result.missing, m)
	}
	sort.Slice(result.missing, func(i, j int) bool { return result.missing[i].Package < result.missing[j].Package })
	return result, nil
}

func planHashes(rows []*model.PatchPlanTarget) (string, string) {
	ids, packages := []string{}, []string{}
	for _, r := range rows {
		identity, _ := json.Marshal([]any{r.AgentID, r.ResourceID, r.Family, r.Arch})
		ids = append(ids, string(identity))
		packages = append(packages, fmt.Sprintf("%d:%s", r.AgentID, sha256Hex(r.PackagesJSON)))
	}
	sort.Strings(ids)
	sort.Strings(packages)
	return sha256Hex(strings.Join(ids, "\n")), sha256Hex(strings.Join(packages, "\n"))
}
