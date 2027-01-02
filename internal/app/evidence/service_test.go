package evidence

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/auth"
	patchsvc "github.com/tuxbuddy/manage-service/internal/app/patch"
	"github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func newEvidenceTestEnv(t *testing.T) (*Service, *patchsvc.Service, *model.User, uint64, uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth:  conf.AuthConfig{JWTSecret: "test-secret", TokenTTLHours: 1, AdminInitialPassword: "admin-test-pass"},
		Agent: conf.AgentConfig{OfflineThresholdSec: 180},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	ctx := context.Background()
	if _, err := auth.NewService().EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	proj, err := project.NewService().Create(ctx, admin, "证据测试项目", "evidence-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	ids := make([]uint64, 0, 2)
	for i := 0; i < 2; i++ {
		a := &model.Agent{AgentUUID: "ev-agent-" + string(rune('a'+i)), ProjectID: proj.ID,
			Hostname: "ehost-" + string(rune('a'+i)), OSFamily: "opencloudos", Arch: "x86_64",
			AgentInstalled: true, Status: model.AgentStatusAllowed, LastSeenAt: now, RegisteredAt: now}
		if err := dao.NewAgentRepository().Create(ctx, a); err != nil {
			t.Fatalf("create agent: %v", err)
		}
		ids = append(ids, a.ID)
	}
	finding := &model.VulnerabilityFinding{ProjectID: proj.ID, AgentID: ids[0], VulnerabilityID: "OSV-1", CVEID: "CVE-2026-0001",
		Summary: "openssl crit", Severity: "CRITICAL", PackageName: "openssl", InstalledVersion: "3.0.1",
		FixedVersion: "3.0.2", Arch: "x86_64", Ecosystem: "OpenCloudOS:9", Source: "osv", Status: model.VulnStatusOpen,
		FirstSeenAt: now, LastSeenAt: now}
	if err := db.GetDB().Create(&model.InstancePackage{AgentID: ids[0], Name: finding.PackageName, Version: finding.InstalledVersion, Arch: finding.Arch, Source: "rpm", CollectedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := dao.NewVulnRepository().CreateFindings(ctx, []*model.VulnerabilityFinding{finding}); err != nil {
		t.Fatalf("seed findings: %v", err)
	}
	pkg := &model.InstancePackage{AgentID: ids[1], Name: "bash", Version: "5.2", Arch: "x86_64", Source: "rpm", CollectedAt: now}
	if err := db.GetDB().Create(pkg).Error; err != nil {
		t.Fatalf("seed package: %v", err)
	}
	return NewService(), patchsvc.NewService(nil), admin, proj.ID, ids[0]
}

func TestEvidenceListAggregatesSources(t *testing.T) {
	svc, patchSvc, admin, projectID, agentID := newEvidenceTestEnv(t)
	ctx := context.Background()
	baseline, err := patchSvc.CreateBaseline(ctx, admin, projectID, patchsvc.BaselineInput{Name: "基线", Rules: patchsvc.BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatalf("create baseline: %v", err)
	}
	if _, err := patchSvc.Assess(ctx, admin, projectID, baseline.ID, "manual"); err != nil {
		t.Fatalf("assess: %v", err)
	}
	now := time.Now().UTC()
	vt := &model.VerificationTask{ProjectID: projectID, AgentID: agentID, ResourceID: "ev-agent-a",
		Status: model.VerifyStatusSucceeded, EvidenceID: "verify-ev-1",
		EvidenceJSON: "{\"evidence_id\":\"verify-ev-1\",\"generated_at\":\"" + now.Format(time.RFC3339) + "\",\"verdict\":\"succeeded\"}",
		CreatedAt:    now, UpdatedAt: now}
	if err := db.GetDB().Create(vt).Error; err != nil {
		t.Fatalf("seed verification task: %v", err)
	}
	dt := &model.DiagnosisTask{ProjectID: projectID, AgentID: agentID, ResourceID: "ev-agent-a",
		Template: "sched_offcpu", Status: model.DiagnosisTaskSucceeded, CreatedAt: now, UpdatedAt: now}
	if err := db.GetDB().Create(dt).Error; err != nil {
		t.Fatalf("seed diagnosis task: %v", err)
	}
	bpfEv := &model.BPFKernelEvent{EventID: "bpf-ev-1", AgentID: agentID, ResourceID: "ev-agent-a",
		Kind: "memory.oom", Severity: "critical", Value: 1, Unit: "count", Quality: "valid",
		ObservedAt: now, IngestedAt: now}
	if err := db.GetDB().Create(bpfEv).Error; err != nil {
		t.Fatalf("seed bpf kernel event: %v", err)
	}
	all, err := svc.List(ctx, admin, projectID, Filter{})
	if err != nil {
		t.Fatalf("list evidence: %v", err)
	}
	sources := map[string]int{}
	for _, r := range all.List {
		sources[r.Source]++
	}
	if all.Total != 5 || sources["patch"] != 2 || sources["verification"] != 1 || sources["diagnosis"] != 1 || sources["bpf"] != 1 {
		t.Fatalf("unexpected aggregate: total=%d sources=%+v", all.Total, sources)
	}
	byRes, err := svc.List(ctx, admin, projectID, Filter{ResourceID: "ev-agent-a"})
	if err != nil || byRes.Total != 4 {
		t.Fatalf("resource filter: total=%d err=%v", byRes.Total, err)
	}
	mem, err := svc.List(ctx, admin, projectID, Filter{Kind: "memory"})
	if err != nil || mem.Total != 1 || mem.List[0].Source != "bpf" || mem.List[0].Kind != "memory.oom" {
		t.Fatalf("bpf kind prefix filter: %+v err=%v", mem, err)
	}
	diag, err := svc.List(ctx, admin, projectID, Filter{Kind: "diagnosis"})
	if err != nil || diag.Total != 1 || diag.List[0].Kind != "diagnosis.sched_offcpu" {
		t.Fatalf("kind prefix filter: %+v err=%v", diag, err)
	}
	lookup, err := svc.List(ctx, admin, projectID, Filter{EvidenceID: "verify-ev-1"})
	if err != nil || lookup.Total != 1 || lookup.List[0].Source != "verification" {
		t.Fatalf("evidence_id lookup: %+v err=%v", lookup, err)
	}
	patchOnly, err := svc.List(ctx, admin, projectID, Filter{Source: "patch"})
	if err != nil || patchOnly.Total != 2 {
		t.Fatalf("source filter: total=%d err=%v", patchOnly.Total, err)
	}
	foundPatch := false
	for _, r := range patchOnly.List {
		if r.Source == "patch" && r.Kind == "patch.compliance" && r.Quality == "valid" && r.Value != nil {
			foundPatch = true
		}
	}
	if !foundPatch {
		t.Fatalf("expected patch.compliance evidence with value: %+v", patchOnly.List)
	}
}

func TestEvidenceLookupOlderThanRecentPage(t *testing.T) {
	s, _, u, p, agentID := newEvidenceTestEnv(t)
	rows := []model.PatchAssessment{}
	for i := range 240 {
		id := "old-evidence"
		if i > 0 {
			id = fmt.Sprintf("new-%d", i)
		}
		rows = append(rows, model.PatchAssessment{RunID: uint64(i + 1), ProjectID: p, AgentID: agentID, ResourceID: "ev-agent-a", EvidenceID: id, EvidenceKind: "patch.compliance", EvidenceQuality: "valid", EvaluatedAt: time.Now().UTC()})
	}
	if err := db.GetDB().CreateInBatches(rows, 50).Error; err != nil {
		t.Fatal(err)
	}
	result, err := s.List(t.Context(), u, p, Filter{EvidenceID: "old-evidence", Limit: 1})
	if err != nil || result.Total != 1 || result.List[0].EvidenceID != "old-evidence" {
		t.Fatal(result, err)
	}
	other, err := s.List(t.Context(), u, p, Filter{EvidenceID: "old-evidence", ResourceID: "ev-agent-b"})
	if err != nil || other.Total != 0 {
		t.Fatal(other, err)
	}
}
