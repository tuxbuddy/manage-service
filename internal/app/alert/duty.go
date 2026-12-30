package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	"github.com/tuxbuddy/manage-service/internal/app/event"
	"github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/app/otelexport"
	"github.com/tuxbuddy/manage-service/internal/app/plugindata"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const defaultDutyGroup = "项目值班组"

func dutyError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, dao.ErrDutyConflict):
		return apperrors.Conflict("记录已变化，请刷新后重试")
	case errors.Is(err, gorm.ErrRecordNotFound):
		return apperrors.NotFound("记录不存在")
	default:
		return apperrors.Wrap(apperrors.CodeDBError, "操作值班记录失败", err)
	}
}

func validName(v string, n int) bool {
	return v != "" && utf8.ValidString(v) && utf8.RuneCountInString(v) <= n && strings.IndexFunc(v, unicode.IsControl) < 0
}

func (s *Service) policy(ctx context.Context, project uint64) (*model.DutyPolicy, error) {
	p, err := s.rules.Policy(ctx, project)
	if p == nil && err == nil {
		p = &model.DutyPolicy{ProjectID: project, DefaultGroup: defaultDutyGroup}
	}
	return p, err
}

func (s *Service) dutyAccess(ctx context.Context, u *model.User, project uint64) (bool, error) {
	if _, err := s.projects.Get(ctx, u, project); err != nil {
		return false, err
	}
	role, err := s.projects.AccessRole(ctx, u, project)
	return role == projectsvc.GlobalRole || role == model.ProjectRoleAdmin, err
}

type DutyView struct {
	Policy             *model.DutyPolicy    `json:"policy"`
	Silences           []model.AlertSilence `json:"silences"`
	Admin              bool                 `json:"admin"`
	Groups             []string             `json:"groups"`
	ActiveChannels     int                  `json:"active_channels"`
	DefaultChannels    int                  `json:"default_channels"`
	EscalationChannels int                  `json:"escalation_channels"`
}

func (s *Service) Duty(ctx context.Context, u *model.User, project uint64) (*DutyView, error) {
	admin, err := s.dutyAccess(ctx, u, project)
	if err != nil {
		return nil, err
	}
	p, err := s.policy(ctx, project)
	if err != nil {
		return nil, dutyError(err)
	}
	muted, err := s.rules.Silences(ctx, project, s.now(), false)
	if err != nil {
		return nil, dutyError(err)
	}
	routes, err := s.routes(ctx, project, s.now())
	if err != nil {
		return nil, dutyError(err)
	}
	names := map[string]bool{p.DefaultGroup: true}
	if p.EscalationGroup != "" {
		names[p.EscalationGroup] = true
	}
	view := &DutyView{Policy: p, Silences: muted, Admin: admin}
	for _, ch := range routes.channels {
		if ch.StatusOnly && p.ExternalOnly || !p.ExternalOnly && !ch.StatusOnly && (ch.GroupName == "" || ch.GroupName == p.DefaultGroup) {
			view.DefaultChannels++
		}
		if !ch.StatusOnly && !p.ExternalOnly && p.EscalationGroup != "" && ch.GroupName == p.EscalationGroup {
			view.EscalationChannels++
		}
		if ch.StatusOnly || !p.ExternalOnly {
			view.ActiveChannels++
		}
		if ch.GroupName != "" && !ch.StatusOnly {
			names[ch.GroupName] = true
		}
	}
	for n := range names {
		view.Groups = append(view.Groups, n)
	}
	sort.Strings(view.Groups)
	return view, nil
}

func (s *Service) auditDuty(ctx context.Context, u *model.User, project, id uint64, action string) {
	b, _ := json.Marshal(map[string]any{"project_id": project, "object_id": id, "result_action": action})
	kind, idText := actorTypeOf(u), actorIDOf(u)
	if sa, ok := authsvc.ServiceAccountFrom(ctx); ok && sa != nil {
		kind = model.ActorTypeService
		idText = fmt.Sprintf("svc:%d", sa.ID)
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: userIDOrZero(u), Username: operatorDisplayName(u), Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/incidents/" + action, ModuleID: "alert", ResourceType: "incident", ResourceID: fmt.Sprint(id),
		Status: 200, Detail: string(b), ActorType: kind, ActorID: idText, SemanticAction: model.SemanticAlertDuty,
	})
}

func (s *Service) SetDuty(ctx context.Context, u *model.User, project uint64, p model.DutyPolicy) (*model.DutyPolicy, error) {
	if err := s.requireRuleAdmin(ctx, u, project); err != nil {
		return nil, err
	}
	p.DefaultGroup = strings.TrimSpace(p.DefaultGroup)
	p.EscalationGroup = strings.TrimSpace(p.EscalationGroup)
	if !validName(p.DefaultGroup, 128) || p.ClaimTimeoutSec < 0 || p.ClaimTimeoutSec > 7*86400 ||
		(p.ClaimTimeoutSec > 0 && (!validName(p.EscalationGroup, 128) || p.EscalationGroup == p.DefaultGroup || p.ExternalOnly)) ||
		(p.ClaimTimeoutSec == 0 && p.EscalationGroup != "") {
		return nil, apperrors.BadRequest("指定项目值班组。转派时限须在七天内，并指定不同的后备组。外部值班请关闭本地转派")
	}
	p.ProjectID = project
	p.UpdatedByID = u.ID
	p.UpdatedAt = s.now()
	if err := s.rules.SavePolicy(ctx, &p, func(i *model.Incident, prev *model.DutyPolicy) *model.IncidentEvent {
		return s.reconcilePolicy(i, u, prev, &p)
	}); err != nil {
		return nil, dutyError(err)
	}
	s.auditDuty(ctx, u, project, project, "policy")
	return &p, nil
}

// Mute requires explicit confirmation for a silence without a target. Check
// the normalized scope, and never store a confirmation for reuse.
func (s *Service) Mute(ctx context.Context, u *model.User, project uint64, m model.AlertSilence, confirmAll bool) (*model.AlertSilence, error) {
	if err := s.requireRuleAdmin(ctx, u, project); err != nil {
		return nil, err
	}
	m.Reason = strings.TrimSpace(m.Reason)
	m.GroupName = strings.TrimSpace(m.GroupName)
	m.Kind = strings.TrimSpace(m.Kind)
	all := m.GroupName == "" && m.AgentID == 0 && m.Kind == "" && m.Severity == ""
	if all != confirmAll {
		return nil, apperrors.BadRequest("静默范围与确认不一致。仅在明确确认全部告警时设置 confirm_all=true")
	}
	now := s.now()
	if !validName(m.Reason, 512) || m.StartsAt.IsZero() || !m.EndsAt.After(now) || !m.StartsAt.Before(m.EndsAt) ||
		m.EndsAt.Sub(m.StartsAt) > 90*24*time.Hour || m.GroupName != "" && !validName(m.GroupName, 128) ||
		m.Kind != "" && !validName(m.Kind, 64) || !validDutySeverity(m.Severity) {
		return nil, apperrors.BadRequest("请填写维护原因、有效范围和截止时间，最长 90 天")
	}
	if m.AgentID > 0 {
		a, err := s.agents.GetByID(ctx, m.AgentID)
		if err != nil || a.ProjectID != project {
			return nil, apperrors.BadRequest("维护节点不属于该项目")
		}
	}
	m.ID = 0
	m.ProjectID = project
	m.CreatedAt = now
	m.StartsAt = m.StartsAt.UTC()
	m.EndsAt = m.EndsAt.UTC()
	m.CreatedByID = u.ID
	m.CreatedByName = operatorDisplayName(u)
	m.CanceledAt = nil
	m.CanceledByID = 0
	if err := s.rules.AddSilence(ctx, &m); err != nil {
		return nil, dutyError(err)
	}
	s.auditDuty(ctx, u, project, m.ID, "silence")
	return &m, nil
}

func (s *Service) Unmute(ctx context.Context, u *model.User, project, id uint64) error {
	if err := s.requireRuleAdmin(ctx, u, project); err != nil {
		return err
	}
	if err := s.rules.CancelSilence(ctx, project, id, u.ID, s.now()); err != nil {
		return dutyError(err)
	}
	s.auditDuty(ctx, u, project, id, "cancel_silence")
	return nil
}

func validDutySeverity(v string) bool {
	return v == "" || v == "info" || v == "warning" || v == "critical"
}

func (s *Service) scopeChannel(ctx context.Context, u *model.User, scope model.ChannelScope) (model.ChannelScope, error) {
	scope.GroupName = strings.TrimSpace(scope.GroupName)
	scope.Environment = strings.TrimSpace(scope.Environment)
	if scope.ProjectID == 0 {
		if scope.GroupName != "" || scope.Environment != "" || scope.MinSeverity != "" || scope.StatusOnly {
			return scope, apperrors.BadRequest("渠道必须先绑定项目")
		}
		return scope, nil
	}
	if _, err := s.projects.Get(ctx, u, scope.ProjectID); err != nil {
		return scope, err
	}
	if scope.GroupName != "" && !validName(scope.GroupName, 128) || scope.Environment != "" && !validName(scope.Environment, 128) || !validDutySeverity(scope.MinSeverity) {
		return scope, apperrors.BadRequest("渠道责任组、环境或最低级别无效")
	}
	if scope.StatusOnly && scope.GroupName != "" {
		return scope, apperrors.BadRequest("状态同步渠道不能同时呼叫责任组")
	}
	return scope, nil
}

func matchesChannel(ch *model.AlertChannel, project uint64, env, priority string) bool {
	return ch.ProjectID == project && project != 0 && ch.Enabled && (ch.Environment == "" || ch.Environment == env) &&
		(ch.MinSeverity == "" || severityRank(priority) >= severityRank(ch.MinSeverity))
}

// Ark provides names, never endpoints. Match only an explicitly configured
// group in this project, and do not page every owner of a shared host.
func responsibleGroup(ark agentsvc.AssetContext, channels []*model.AlertChannel, a *model.AlertInstance, p *model.DutyPolicy) (string, string) {
	if p.ExternalOnly {
		return p.DefaultGroup, "external"
	}
	if ark.State != "linked" {
		return p.DefaultGroup, "project"
	}
	var apps []string
	for _, app := range ark.Applications {
		apps = append(apps, app.Owners...)
	}
	for _, names := range [][]string{apps, ark.HostOwners, ark.EnvironmentOwners} {
		match := ""
		for _, name := range names {
			for _, ch := range channels {
				if ch.StatusOnly || name == "" || ch.GroupName != name || !matchesChannel(ch, p.ProjectID, a.Environment, a.Severity) {
					continue
				}
				if match != "" && name != match {
					return p.DefaultGroup, "ambiguous"
				}
				match = name
			}
		}
		if match != "" {
			return match, "ark"
		}
	}
	return p.DefaultGroup, "project"
}

type TelemetryView struct {
	AuditWrites      *auditsvc.WriteStatus               `json:"audit_writes,omitempty"`
	EventWatch       *event.WatchStatus                  `json:"event_watch,omitempty"`
	OpsPull          *ingestguard.OpsPullStatus          `json:"ops_pull,omitempty"`
	Rollup           *metric.RollupWorkerStatus          `json:"rollup_worker,omitempty"`
	Histograms       *bpftelemetry.HistogramWriteStatus  `json:"histogram_writes,omitempty"`
	Traffic          *ingestguard.TrafficStatus          `json:"agent_traffic,omitempty"`
	HeartbeatStorage *ingestguard.HeartbeatStorageStatus `json:"heartbeat_storage,omitempty"`
	IncompleteWrites *dao.IncompleteWriteStatus          `json:"incomplete_writes,omitempty"`
	PluginUploads    *plugindata.UploadStatus            `json:"plugin_uploads,omitempty"`
	HostReplay       *metric.HostReplayStatus            `json:"host_replay,omitempty"`
	SQLiteWrites     *dao.SQLiteWriteStatus              `json:"sqlite_writes,omitempty"`
	Ingest           *ingestguard.Status                 `json:"ingest,omitempty"`
	Export           otelexport.OperationalStatus        `json:"export"`
	Store            metric.StoreStatus                  `json:"store"`
}

func (s *Service) TelemetryStatus(ctx context.Context, u *model.User, project uint64) (*TelemetryView, error) {
	if _, err := s.dutyAccess(ctx, u, project); err != nil {
		return nil, err
	}
	view := &TelemetryView{Export: otelexport.Current(u.IsSuperAdmin), Store: s.metrics.svc.StoreStatus(u.IsSuperAdmin)}
	if u.IsSuperAdmin {
		audit := auditsvc.WriteSnapshot()
		view.AuditWrites = &audit
		watch := event.WatchSnapshot()
		view.EventWatch = &watch
		worker := metric.RollupWorkerSnapshot()
		view.Rollup = &worker
		histograms := bpftelemetry.HistogramWrites()
		view.Histograms = &histograms
		replay := metric.HostReplaySnapshot()
		view.HostReplay = &replay
		plugin := plugindata.UploadSnapshot()
		view.PluginUploads = &plugin
		pull := ingestguard.OpsPullSnapshot()
		view.OpsPull = &pull
		view.Ingest = ingestguard.Snapshot()
		view.Traffic = ingestguard.CurrentTraffic().Snapshot()
		storage := ingestguard.HeartbeatStorageSnapshot()
		view.HeartbeatStorage = &storage
		missed := dao.IncompleteWrites()
		view.IncompleteWrites = &missed
		if view.Store.Storage == "sqlite" {
			status := dao.TelemetryWriteStatus()
			view.SQLiteWrites = &status
		}
	}
	return view, nil
}

// EventReceipts returns project-specific Webhook outcomes only. Global
// subscriber administration and retry remain on the event administration API.
func (s *Service) EventReceipts(ctx context.Context, u *model.User, project, before uint64, status string) (*dao.EventReceiptPage, error) {
	if u == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if !u.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	if project == 0 {
		return nil, apperrors.BadRequest("project is required")
	}
	if _, err := s.dutyAccess(ctx, u, project); err != nil {
		return nil, err
	}
	switch status {
	case "", model.EventDeliveryPending, model.EventDeliveryDelivered, model.EventDeliveryDead:
	default:
		return nil, apperrors.BadRequest("invalid event delivery status")
	}
	rows, err := dao.NewEventRepository().ProjectReceipts(ctx, project, before, status)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load event receipts", err)
	}
	return rows, nil
}

// Apply policy edits only to still-open work. Preserve explicit transfers,
// existing owners and previous escalations. A no-op save must never extend
// an existing deadline. Editing policy does not replay historical pages.
func (s *Service) reconcilePolicy(i *model.Incident, u *model.User, prev, p *model.DutyPolicy) *model.IncidentEvent {
	before, source, by := i.GroupName, i.AssignmentSource, i.ClaimBy
	i.GroupName = effectiveGroup(i, p)
	if source == "external" && !p.ExternalOnly {
		i.AssignmentSource = "project"
	}
	if p.ExternalOnly && (source == "project" || source == "ambiguous") {
		i.AssignmentSource = "external"
	}
	switch {
	case i.OwnerID != 0 || i.EscalatedAt != nil || p.ExternalOnly || p.ClaimTimeoutSec == 0 || i.GroupName == p.EscalationGroup:
		i.ClaimBy = nil
	case i.ClaimBy == nil || prev.ClaimTimeoutSec != p.ClaimTimeoutSec || before != i.GroupName:
		armDeadline(i, p, p.UpdatedAt)
	}
	if before == i.GroupName && source == i.AssignmentSource && by == i.ClaimBy {
		return nil
	}
	i.UpdatedAt = p.UpdatedAt
	return s.dutyEvent(i, u, "policy", "项目值班策略更新，已同步责任组和认领时限")
}
