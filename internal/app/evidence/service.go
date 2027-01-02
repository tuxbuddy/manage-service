// Package evidence 统一证据查询面（Evidence Query Plane）。
//
// TuxBuddy 的 Evidence Contract 要求证据统一表达（evidence_id / resource_id /
// kind / quality / reason / observed_at / value），但证据目前分散在各域：
// 补丁评估（patch.compliance）、修复效果验证（verification.result）、
// 诊断任务（diagnosis.<template>）。本域只做**只读聚合**，把这些域里已落库的
// 结构化证据归一化成同一种 Record，供 AI 诊断、审计与控制台按 resource_id /
// evidence_id / kind 消费。
package evidence

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Record 统一证据记录（对齐 Evidence Contract v0 的只读投影）。
type Record struct {
	AgentID    uint64 `json:"agent_id"`
	Verdict    string `json:"verdict,omitempty"`
	EvidenceID string `json:"evidence_id"`
	ResourceID string `json:"resource_id,omitempty"`
	Kind       string `json:"kind"`
	Quality    string `json:"quality"`
	Reason     string `json:"reason,omitempty"`
	// Source 证据来源域：patch / verification / diagnosis / bpf。
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at"`
	Value      *float64  `json:"value,omitempty"`
	Unit       string    `json:"unit,omitempty"`
	// Ref 关联对象引用（如 patch-assessment:12 / verification:3 / diagnosis:7 / bpf-event:9）。
	Ref string `json:"ref,omitempty"`
	// ArtifactRef 大体积证据的制品引用（诊断产物 / BPF 附件），可选。
	ArtifactRef string `json:"artifact_ref,omitempty"`
}

// Filter 证据查询过滤条件。
type Filter struct {
	ResourceID string
	Kind       string
	Source     string
	EvidenceID string
	Limit      int
}

// ListResult 证据列表结果。
type ListResult struct {
	Total int      `json:"total"`
	List  []Record `json:"list"`
}

// Service 证据查询服务（只读聚合）。
type Service struct {
	projects  *projectsvc.Service
	patches   *dao.PatchRepository
	verifies  *dao.VerificationRepository
	diagnoses *dao.DiagnosisRepository
	bpf       *dao.BPFTelemetryRepository
}

// NewService 构造证据查询服务。
func NewService() *Service {
	return &Service{
		projects: projectsvc.NewService(), patches: dao.NewPatchRepository(),
		verifies: dao.NewVerificationRepository(), diagnoses: dao.NewDiagnosisRepository(),
		bpf: dao.NewBPFTelemetryRepository(),
	}
}

// List 聚合查询项目内证据（按 observed_at 倒序，支持 resource_id / kind / source / evidence_id 过滤）。
func (s *Service) List(ctx context.Context, operator *model.User, projectID uint64, f Filter) (*ListResult, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	switch f.Source {
	case "", "patch", "verification", "diagnosis", "bpf":
	default:
		return nil, apperrors.BadRequest("invalid evidence source")
	}
	if len(f.ResourceID) > 128 || len(f.Kind) > 128 || len(f.EvidenceID) > 256 {
		return nil, apperrors.BadRequest("evidence filter too long")
	}
	q := dao.EvidenceQuery{ID: f.EvidenceID, Resource: f.ResourceID, Kind: f.Kind, Limit: 201}
	records := []Record{}
	if f.Source == "" || f.Source == "patch" {
		rows, err := s.patches.AssessmentEvidence(ctx, projectID, q)
		if err != nil {
			return nil, apperrors.WrapDB(err)
		}
		for _, r := range rows {
			records = append(records, patchRecord(r))
		}
		if f.Kind == "" || kindMatches("patch.version", f.Kind) {
			ts, err := s.patches.VersionEvidence(ctx, projectID, q)
			if err != nil {
				return nil, apperrors.WrapDB(err)
			}
			for _, t := range ts {
				r := Record{AgentID: t.AgentID, ResourceID: t.ResourceID, EvidenceID: t.VerificationID, ObservedAt: *t.VerifiedAt, Quality: "valid", Source: "patch", Kind: "patch.version", Verdict: t.Stage, Ref: fmt.Sprintf("patch-plan:%d", t.PlanID)}
				if t.Stage != model.PatchStageDone {
					r.Quality = "stale"
					r.Reason = "target has not completed all required stages"
				}
				records = append(records, r)
			}
		}
	}
	if (f.Source == "" || f.Source == "verification") && (f.Kind == "" || kindMatches("verification.result", f.Kind)) {
		rows, err := s.verifies.VerificationEvidence(ctx, projectID, q)
		if err != nil {
			return nil, apperrors.WrapDB(err)
		}
		for _, r := range rows {
			records = append(records, verificationRecord(r))
		}
	}
	if f.Source == "" || f.Source == "diagnosis" {
		rows, err := s.diagnoses.DiagnosisEvidence(ctx, projectID, q)
		if err != nil {
			return nil, apperrors.WrapDB(err)
		}
		for _, r := range rows {
			records = append(records, diagnosisRecord(r))
		}
	}
	if f.Source == "" || f.Source == "bpf" {
		rows, err := s.bpf.EventEvidence(ctx, projectID, q)
		if err != nil {
			return nil, apperrors.WrapDB(err)
		}
		for _, r := range rows {
			records = append(records, bpfRecord(r))
		}
	}
	filtered := make([]Record, 0, len(records))
	for _, r := range records {
		if f.ResourceID != "" && r.ResourceID != f.ResourceID {
			continue
		}
		if f.Kind != "" && !kindMatches(r.Kind, f.Kind) {
			continue
		}
		if f.EvidenceID != "" && r.EvidenceID != f.EvidenceID {
			continue
		}
		filtered = append(filtered, r)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		if !filtered[i].ObservedAt.Equal(filtered[j].ObservedAt) {
			return filtered[i].ObservedAt.After(filtered[j].ObservedAt)
		}
		return filtered[i].EvidenceID > filtered[j].EvidenceID
	})
	total := len(filtered)
	if f.EvidenceID != "" && total > 1 {
		return nil, apperrors.BadRequest("ambiguous evidence id")
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return &ListResult{Total: total, List: filtered}, nil
}

// kindMatches 精确匹配或前缀匹配（如 kind=diagnosis 命中 diagnosis.sched_offcpu）。
func kindMatches(kind, pattern string) bool {
	if kind == pattern {
		return true
	}
	return strings.HasPrefix(kind, pattern+".")
}

type patchEvidenceJSON struct {
	EvidenceID string    `json:"evidence_id"`
	ResourceID string    `json:"resource_id"`
	Kind       string    `json:"kind"`
	Quality    string    `json:"quality"`
	Reason     string    `json:"reason"`
	ObservedAt time.Time `json:"observed_at"`
	Value      *float64  `json:"value"`
	Unit       string    `json:"unit"`
}

func patchRecord(a *model.PatchAssessment) Record {
	rec := Record{
		AgentID: a.AgentID, Verdict: a.ComplianceStatus, EvidenceID: a.EvidenceID, ResourceID: a.ResourceID, Kind: a.EvidenceKind,
		Quality: a.EvidenceQuality, Reason: a.EvidenceReason, Source: "patch",
		ObservedAt: a.EvaluatedAt, Ref: fmt.Sprintf("patch-assessment:%d", a.ID),
	}
	if strings.TrimSpace(a.EvidenceJSON) != "" {
		var ev patchEvidenceJSON
		if json.Unmarshal([]byte(a.EvidenceJSON), &ev) == nil {
			if ev.EvidenceID != "" && ev.EvidenceID != a.EvidenceID || ev.ResourceID != "" && ev.ResourceID != a.ResourceID {
				rec.Quality = "stale"
				rec.Reason = "inconsistent evidence identity"
				return rec
			}
			if ev.Quality != "" {
				rec.Quality = ev.Quality
			}
			rec.Reason = ev.Reason
			if !ev.ObservedAt.IsZero() {
				rec.ObservedAt = ev.ObservedAt
			}
			rec.Value = ev.Value
			rec.Unit = ev.Unit
		}
	}
	if rec.Quality == "" {
		rec.Quality = "stale"
		rec.Reason = "quality not reported"
	}
	if rec.Kind == "" {
		rec.Kind = "patch.compliance"
	}
	return rec
}

func verificationRecord(t *model.VerificationTask) Record {
	rec := Record{
		AgentID: t.AgentID, Verdict: t.Status, EvidenceID: t.EvidenceID, ResourceID: t.ResourceID, Kind: "verification.result",
		Quality: "valid", Source: "verification", ObservedAt: t.UpdatedAt,
		Ref: fmt.Sprintf("verification:%d", t.ID),
	}
	if t.FinishedAt != nil {
		rec.ObservedAt = *t.FinishedAt
	}
	switch t.Status {
	case model.VerifyStatusInconclusive:
		rec.Quality = "stale"
		rec.Reason = "verification window had no samples or was inconclusive"
	case model.VerifyStatusCanceled:
		rec.Quality = "stale"
		rec.Reason = "verification canceled"
	}
	if strings.TrimSpace(t.EvidenceJSON) != "" {
		var ev struct {
			EvidenceID  string    `json:"evidence_id"`
			GeneratedAt time.Time `json:"generated_at"`
		}
		if json.Unmarshal([]byte(t.EvidenceJSON), &ev) == nil {
			if ev.EvidenceID != "" {
				if ev.EvidenceID != rec.EvidenceID {
					rec.Quality = "stale"
					rec.Reason = "inconsistent verification identity"
				}
			}
			if !ev.GeneratedAt.IsZero() {
				rec.ObservedAt = ev.GeneratedAt
			}
		}
	}
	return rec
}

func diagnosisRecord(t *model.DiagnosisTask) Record {
	rec := Record{
		AgentID: t.AgentID, Verdict: t.Status, EvidenceID: fmt.Sprintf("diag-%d", t.ID), ResourceID: t.ResourceID,
		Kind: "diagnosis." + t.Template, Quality: "valid", Source: "diagnosis",
		ObservedAt: t.UpdatedAt, Ref: fmt.Sprintf("diagnosis:%d", t.ID),
	}
	if t.ArtifactID > 0 {
		rec.ArtifactRef = fmt.Sprintf("artifact:%d", t.ArtifactID)
	}
	if t.FinishedAt != nil {
		rec.ObservedAt = *t.FinishedAt
	}
	return rec
}

// bpfRecord 把内核事件（bpf-event/v1）归一化为统一证据记录；kind 原样保留
// （如 memory.oom / net.tcp_retrans / sched.runqlat），quality/reason 取自摄取层。
func bpfRecord(e *model.BPFKernelEvent) Record {
	val := e.Value
	rec := Record{
		AgentID: e.AgentID, EvidenceID: e.EventID, ResourceID: e.ResourceID, Kind: e.Kind, Quality: e.Quality,
		Reason: e.Reason, Source: "bpf", ObservedAt: e.ObservedAt, Value: &val, Unit: e.Unit,
		Ref: fmt.Sprintf("bpf-event:%d", e.ID), ArtifactRef: e.ArtifactRef,
	}
	if rec.Quality == "" {
		rec.Quality = "stale"
		rec.Reason = "quality not reported"
	}
	return rec
}
