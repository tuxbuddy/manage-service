package alert

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type IncidentView struct {
	Incident   *model.Incident       `json:"incident"`
	Alerts     []model.AlertInstance `json:"alerts"`
	Candidates []model.AlertInstance `json:"candidates"`
	Events     []model.IncidentEvent `json:"events"`
	More       bool                  `json:"more"`
	CanManage  bool                  `json:"can_manage"`
}

type DutyAction struct {
	Action         string `json:"action"`
	Version        uint64 `json:"version"`
	Note           string `json:"note"`
	OwnerID        uint64 `json:"owner_id"`
	GroupName      string `json:"group_name"`
	AlertID        uint64 `json:"alert_id"`
	RelatedID      uint64 `json:"related_id"`
	RelatedVersion uint64 `json:"related_version"`
	Impact         string `json:"impact"`
	NextStep       string `json:"next_step"`
}

func (s *Service) dutyEvent(i *model.Incident, u *model.User, action, note string) *model.IncidentEvent {
	return &model.IncidentEvent{IncidentID: i.ID, ProjectID: i.ProjectID, ActorID: userIDOrZero(u), ActorName: operatorDisplayName(u), Action: action,
		GroupName: i.GroupName, OwnerID: i.OwnerID, OwnerName: i.OwnerName, Note: note, CreatedAt: s.now()}
}

func armDeadline(i *model.Incident, p *model.DutyPolicy, now time.Time) {
	i.ClaimBy = nil
	i.EscalatedAt = nil
	if !p.ExternalOnly && p.ClaimTimeoutSec > 0 && p.EscalationGroup != "" && p.EscalationGroup != i.GroupName && i.OwnerID == 0 {
		deadline := now.Add(time.Duration(p.ClaimTimeoutSec) * time.Second)
		i.ClaimBy = &deadline
	}
}

func (s *Service) incidentFor(ctx context.Context, a *model.AlertInstance, agent *model.Agent) (*model.Incident, error) {
	p, err := s.policy(ctx, a.ProjectID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	i := &model.Incident{ProjectID: a.ProjectID, Title: strings.TrimSpace(a.RuleName), Status: "open", Version: 1, CreatedAt: now, UpdatedAt: now}
	if i.Title == "" {
		i.Title = a.Kind
	}
	var ark agentsvc.AssetContext
	if agent != nil && agent.ID == a.AgentID && agent.ProjectID == a.ProjectID && agent.AgentUUID == a.ResourceID {
		ark = s.assets(ctx, agent)
	}
	var channels []*model.AlertChannel
	if ark.State == "linked" {
		if validName(ark.Environment, 128) {
			a.Environment = ark.Environment
		}
		channels, err = s.rules.ProjectChannels(ctx, a.ProjectID)
		if err != nil {
			return nil, err
		}
	}
	i.GroupName, i.AssignmentSource = responsibleGroup(ark, channels, a, p)
	armDeadline(i, p, now)
	return i, nil
}

func (s *Service) openDuty(ctx context.Context, a *model.AlertInstance, agent *model.Agent, u *model.User) error {
	i, err := s.incidentFor(ctx, a, agent)
	if err != nil {
		return err
	}
	e := s.dutyEvent(i, u, "opened", a.Summary)
	return s.rules.OpenIncident(ctx, a, i, e)
}

// Adopt is explicit for pre-upgrade alerts. A read never creates a case,
// starts an escalation timer or re-sends an old page.
func (s *Service) Adopt(ctx context.Context, u *model.User, alertID uint64) (*model.Incident, error) {
	a, err := s.loadAlert(ctx, alertID)
	if err != nil {
		return nil, err
	}
	if _, err = s.dutyAccess(ctx, u, a.ProjectID); err != nil {
		return nil, err
	}
	if a.IncidentID == 0 {
		var agent *model.Agent
		if a.AgentID > 0 {
			agent, _ = s.agents.GetByID(ctx, a.AgentID)
		}
		if err = s.openDuty(ctx, a, agent, u); err != nil {
			return nil, dutyError(err)
		}
		s.auditDuty(ctx, u, a.ProjectID, a.IncidentID, "opened")
	}
	i, err := s.rules.Incident(ctx, a.ProjectID, a.IncidentID)
	return i, dutyError(err)
}

type IncidentListItem struct {
	model.Incident
	Preview *dao.IncidentPreview `json:"preview"`
}

func (s *Service) ListIncidents(ctx context.Context, u *model.User, project uint64, status string, page, size int) ([]IncidentListItem, int64, error) {
	if _, err := s.dutyAccess(ctx, u, project); err != nil {
		return nil, 0, err
	}
	if _, machine := authsvc.ServiceAccountFrom(ctx); machine && status == "mine" {
		return nil, 0, apperrors.Forbidden("服务账号没有个人值班队列")
	}
	switch status {
	case "open", "closed", "unclaimed", "mine", "":
	default:
		return nil, 0, apperrors.BadRequest("无效的故障状态")
	}
	if page <= 0 || size <= 0 || size > 100 || page > int(^uint(0)>>1)/size {
		return nil, 0, apperrors.BadRequest("invalid page")
	}
	items, total, err := s.rules.Incidents(ctx, project, u.ID, status, size, (page-1)*size)
	if err != nil {
		return nil, 0, dutyError(err)
	}
	previews, err := s.rules.IncidentPreviews(ctx, project, items)
	if err != nil {
		return nil, 0, dutyError(err)
	}
	out := make([]IncidentListItem, len(items))
	for j := range items {
		out[j] = IncidentListItem{Incident: items[j], Preview: previews[items[j].ID]}
	}
	return out, total, nil
}

func (s *Service) GetIncident(ctx context.Context, u *model.User, project, id, ref, before uint64) (*IncidentView, error) {
	admin, err := s.dutyAccess(ctx, u, project)
	if err != nil {
		return nil, err
	}
	i, err := s.rules.Incident(ctx, project, id)
	if err != nil {
		return nil, dutyError(err)
	}
	v := &IncidentView{Incident: i, CanManage: admin || i.OwnerID == u.ID, Alerts: []model.AlertInstance{}, Candidates: []model.AlertInstance{}}
	v.Events, err = s.rules.IncidentEvents(ctx, project, id, before, 51)
	if err != nil {
		return nil, dutyError(err)
	}
	if len(v.Events) > 50 {
		v.More = true
		v.Events = v.Events[:50]
	}
	if before > 0 || i.Status == "merged" {
		return v, nil
	}
	v.Alerts, err = s.rules.IncidentAlerts(ctx, project, id)
	if err != nil {
		return nil, dutyError(err)
	}
	if i.Status == "open" {
		for j := range v.Alerts {
			a := &v.Alerts[j]
			if ref != 0 && ref != a.ID {
				continue
			}
			v.Candidates, err = s.rules.Candidates(ctx, a)
			if err != nil {
				return nil, dutyError(err)
			}
			break
		}
	}
	return v, nil
}

func (s *Service) Act(ctx context.Context, u *model.User, project, id uint64, in DutyAction) (*model.Incident, error) {
	admin, err := s.dutyAccess(ctx, u, project)
	if err != nil {
		return nil, err
	}
	i, err := s.rules.Incident(ctx, project, id)
	if err != nil {
		return nil, dutyError(err)
	}
	if in.Version != i.Version || i.Status == "merged" || (i.Status == "closed") != (in.Action == "reopen") {
		return nil, dutyError(dao.ErrDutyConflict)
	}
	if !admin && i.OwnerID != u.ID && in.Action != "claim" && in.Action != "note" && !(in.Action == "reopen" && i.OwnerID == 0) {
		return nil, apperrors.Forbidden("请先认领，或由当前负责人、项目管理员操作")
	}
	in.Note = strings.TrimSpace(in.Note)
	if len([]rune(in.Note)) > 1024 || in.Note == "" && (in.Action == "note" || in.Action == "close" || in.Action == "reopen" || in.Action == "merge" || in.Action == "split") {
		return nil, apperrors.BadRequest("请填写处置说明，最多 1024 字")
	}
	p, err := s.policy(ctx, project)
	if err != nil {
		return nil, dutyError(err)
	}
	now := s.now()
	i.UpdatedAt = now
	var other *model.Incident
	switch in.Action {
	case "claim":
		// Service account IDs and human user IDs occupy different namespaces.
		if _, machine := authsvc.ServiceAccountFrom(ctx); machine || u.ID == 0 {
			return nil, apperrors.Forbidden("请使用个人账号认领，或指派给项目成员")
		}
		if i.OwnerID != 0 {
			return nil, apperrors.Conflict("已有负责人，请刷新")
		}
		i.OwnerID = u.ID
		i.OwnerName = operatorDisplayName(u)
		i.ClaimBy = nil
	case "assign":
		owner, e := s.rules.DutyMember(ctx, project, in.OwnerID)
		if e != nil {
			return nil, apperrors.BadRequest("请选择当前项目的有效成员")
		}
		i.OwnerID = owner.ID
		i.OwnerName = operatorDisplayName(owner)
		i.ClaimBy = nil
	case "transfer":
		group := strings.TrimSpace(in.GroupName)
		view, e := s.Duty(ctx, u, project)
		if e != nil {
			return nil, e
		}
		allowed := false
		for _, n := range view.Groups {
			if group == n {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, apperrors.BadRequest("请选择本项目的责任组")
		}
		i.GroupName = group
		i.AssignmentSource = "manual"
		i.OwnerID = 0
		i.OwnerName = ""
		armDeadline(i, p, now)
	case "handoff":
		i.Impact = strings.TrimSpace(in.Impact)
		i.NextStep = strings.TrimSpace(in.NextStep)
		if !validName(i.Impact, 512) || !validName(i.NextStep, 512) {
			return nil, apperrors.BadRequest("请填写影响范围和下一步，各不超过 512 字")
		}
		in.Note = i.Impact + " → " + i.NextStep
		if len([]rune(in.Note)) > 1024 {
			return nil, apperrors.BadRequest("交接内容合计过长")
		}
	case "note":
	case "close":
		i.Status = "closed"
		i.ClosedAt = &now
		i.ClaimBy = nil
	case "reopen":
		i.Status = "open"
		i.ClosedAt = nil
		i.GroupName = effectiveGroup(i, p)
		if i.OwnerID != 0 {
			if _, e := s.rules.DutyMember(ctx, project, i.OwnerID); e != nil && i.OwnerID != u.ID {
				i.OwnerID = 0
				i.OwnerName = ""
			}
		}
		armDeadline(i, p, now)
	case "merge":
		if in.RelatedID == 0 || in.RelatedID == id {
			return nil, apperrors.BadRequest("请选择其他故障记录")
		}
		other, err = s.rules.Incident(ctx, project, in.RelatedID)
		if err != nil {
			return nil, dutyError(err)
		}
		if other.Version != in.RelatedVersion || other.Status != "open" {
			return nil, dutyError(dao.ErrDutyConflict)
		}
		if !admin && other.OwnerID != 0 && other.OwnerID != u.ID {
			return nil, apperrors.Forbidden("不能合并其他负责人已认领的记录")
		}
		other.Status = "merged"
		other.MergedInto = i.ID
		other.ClaimBy = nil
		other.UpdatedAt = now
	case "split":
		a, e := s.rules.GetInstance(ctx, in.AlertID)
		if e != nil || a.ProjectID != project || a.IncidentID != id {
			return nil, apperrors.BadRequest("告警不属于本记录")
		}
		var node *model.Agent
		if a.AgentID != 0 {
			node, _ = s.agents.GetByID(ctx, a.AgentID)
		}
		other, err = s.incidentFor(ctx, a, node)
		if err != nil {
			return nil, dutyError(err)
		}
	default:
		return nil, apperrors.BadRequest("无效的故障操作")
	}
	event := s.dutyEvent(i, u, in.Action, in.Note)
	switch in.Action {
	case "merge":
		event.RelatedID = other.ID
		err = s.rules.MergeIncidents(ctx, i, other, event)
	case "split":
		event.AlertID = in.AlertID
		err = s.rules.SplitIncident(ctx, i, other, event)
	default:
		err = s.rules.UpdateIncident(ctx, i, event)
	}
	if err != nil {
		return nil, dutyError(err)
	}
	s.auditDuty(ctx, u, project, id, in.Action)
	switch in.Action {
	case "assign", "claim", "reopen", "close", "transfer":
		s.notifyDutyChange(ctx, i, event)
	}
	if in.Action == "split" {
		return other, nil
	}
	return i, nil
}

// EscalateDue is safe to run from successive leader pods. Revision fencing
// ensures a claim racing a timeout wins or loses as a single transaction.
func (s *Service) EscalateDue(ctx context.Context) error {
	now := s.now()
	for cursor := uint64(0); ; {
		rows, err := s.rules.UnclaimedDue(ctx, now, cursor, 100)
		if err != nil {
			return err
		}
		for j := range rows {
			i := &rows[j]
			cursor = i.ID
			p, err := s.policy(ctx, i.ProjectID)
			if err != nil {
				return err
			}
			if p.ExternalOnly || p.ClaimTimeoutSec <= 0 || p.EscalationGroup == "" || p.EscalationGroup == i.GroupName {
				continue
			}
			prior := i.GroupName
			i.ClaimBy = nil
			i.EscalatedAt = &now
			i.UpdatedAt = now
			i.GroupName = p.EscalationGroup
			i.AssignmentSource = "timeout"
			event := s.dutyEvent(i, nil, "escalate", fmt.Sprintf("%s 未在时限内认领", prior))
			if err = s.rules.UpdateIncident(ctx, i, event); errors.Is(err, dao.ErrDutyConflict) {
				continue
			}
			if err != nil {
				return err
			}
			s.auditDuty(ctx, nil, i.ProjectID, i.ID, "escalate")
			s.notifyDutyChange(ctx, i, event)
		}
		if len(rows) < 100 {
			return nil
		}
	}
}
