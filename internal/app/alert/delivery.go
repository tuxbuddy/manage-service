package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

func (s *Service) Deliveries(ctx context.Context, u *model.User, project, incident, alertID, before uint64) ([]model.AlertDelivery, error) {
	if _, err := s.dutyAccess(ctx, u, project); err != nil {
		return nil, err
	}
	rows, err := s.rules.Deliveries(ctx, project, incident, alertID, before, 50)
	return rows, dutyError(err)
}

// A relative URL is safe without trusting Host, X-Forwarded-Host or inbound
// annotations. An explicitly configured origin makes it usable off-site.
func caseLink(project, id, alertID uint64) string {
	origin := ""
	if u, err := url.Parse(strings.TrimSpace(os.Getenv("ALERT_CONSOLE_ORIGIN"))); err == nil && u.Host != "" && u.User == nil && (u.Scheme == "https" || u.Scheme == "http") && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == "" {
		origin = u.Scheme + "://" + u.Host
	}
	q := url.Values{"project_id": {fmt.Sprint(project)}}
	if id != 0 {
		q.Set("incident_id", fmt.Sprint(id))
	}
	if alertID != 0 {
		q.Set("alert_id", fmt.Sprint(alertID))
	}
	return origin + "/#/manage/alerts?" + q.Encode()
}

func (s *Service) notifyDutyChange(ctx context.Context, i *model.Incident, e *model.IncidentEvent) {
	rows, err := s.rules.IncidentAlerts(ctx, i.ProjectID, i.ID)
	if err != nil {
		return
	}
	if len(rows) == 0 {
		// Retention can remove all member alerts from a long-lived case.
		// The timeline is intact but there is no longer a signal to route.
		if e.ID != 0 {
			_ = s.rules.FinishRoute(ctx, e.ID)
		}
		return
	}
	// One status change per case. Use the highest-severity member for routing.
	chosen := &rows[0]
	for k := range rows {
		if severityRank(rows[k].Severity) > severityRank(chosen.Severity) {
			chosen = &rows[k]
		}
	}
	s.planNotifications(ctx, []*model.AlertInstance{chosen}, e)
}

type routeSet struct {
	policy   *model.DutyPolicy
	channels []*model.AlertChannel
	silences []model.AlertSilence
}

func (s *Service) routes(ctx context.Context, project uint64, now time.Time) (*routeSet, error) {
	live, e := s.rules.HasProject(ctx, project)
	if e != nil {
		return nil, e
	}
	if !live {
		return &routeSet{policy: &model.DutyPolicy{ProjectID: project, DefaultGroup: defaultDutyGroup}}, nil
	}
	p, err := s.policy(ctx, project)
	if err != nil {
		return nil, err
	}
	channels, err := s.rules.ProjectChannels(ctx, project)
	if err != nil {
		return nil, err
	}
	// Channel 0 is reserved for a project-bound legacy environment webhook.
	if conf.GlobalConfig != nil && conf.GlobalConfig.Alert.WebhookURL != "" && os.Getenv("ALERT_WEBHOOK_PROJECT_ID") == strconv.FormatUint(project, 10) && project != 0 {
		cfg, _ := json.Marshal(ChannelConfig{URL: conf.GlobalConfig.Alert.WebhookURL})
		channels = append(channels, &model.AlertChannel{ChannelScope: model.ChannelScope{ProjectID: project}, Enabled: true, Type: ChannelTypeWebhook, Name: "env-webhook", ConfigJSON: string(cfg)})
	}
	silences, err := s.rules.Silences(ctx, project, now, true)
	if err != nil {
		return nil, err
	}
	return &routeSet{p, channels, silences}, nil
}

func (r *routeSet) silence(a *model.AlertInstance, group string) uint64 {
	for _, m := range r.silences {
		if (m.AgentID == 0 || m.AgentID == a.AgentID) && (m.Kind == "" || m.Kind == a.Kind) && (m.GroupName == "" || m.GroupName == group) && (m.Severity == "" || m.Severity == a.Severity) {
			return m.ID
		}
	}
	return 0
}

func (r *routeSet) allows(ch *model.AlertChannel, a *model.AlertInstance, group, event string) bool {
	if !matchesChannel(ch, a.ProjectID, a.Environment, a.Severity) {
		return false
	}
	if ch.StatusOnly {
		return ch.Type == ChannelTypeWebhook
	}
	if r.policy.ExternalOnly {
		return false
	}
	// Claim and case close are receipts, not additional pages.
	if event == "claim" || event == "close" {
		return false
	}
	if ch.GroupName == "" {
		return group == r.policy.DefaultGroup
	}
	return ch.GroupName == group
}

func (s *Service) plans(ctx context.Context, a *model.AlertInstance, change *model.IncidentEvent, routes *routeSet, now time.Time) ([]model.AlertDelivery, error) {
	group := routes.policy.DefaultGroup
	state := ""
	var owner uint64
	if a.IncidentID > 0 {
		i, err := s.rules.Incident(ctx, a.ProjectID, a.IncidentID)
		if err != nil {
			return nil, err
		}
		group, state, owner = effectiveGroup(i, routes.policy), i.Status, i.OwnerID
	}
	event, key := a.State, a.State
	if event == model.AlertStateDiagnosing {
		event, key = model.AlertStateFiring, model.AlertStateFiring
	}
	if change != nil {
		event = change.Action
		key = fmt.Sprintf("change-%d", change.ID)
	}
	base := model.AlertDelivery{ProjectID: a.ProjectID, IncidentID: a.IncidentID, AlertID: a.ID, EventKey: key,
		Event: event, GroupName: group, Environment: a.Environment, CreatedAt: now, UpdatedAt: now}
	mute := routes.silence(a, group)
	var rows []model.AlertDelivery
	for _, ch := range routes.channels {
		if !routes.allows(ch, a, group, event) {
			continue
		}
		row := base
		row.ChannelID = ch.ID
		row.ChannelName = ch.Name
		row.StatusOnly = ch.StatusOnly
		if !ch.StatusOnly && mute != 0 {
			row.Status = "silenced"
			row.Reason = "maintenance"
			row.SilenceID = mute
		} else {
			row.Status = "pending"
			row.NextAt = &now
			payload := map[string]any{}
			if !ch.StatusOnly {
				raw, err := alertPayload(a)
				if err != nil {
					return nil, err
				}
				if err = json.Unmarshal(raw, &payload); err != nil {
					return nil, err
				}
				payload["group_name"] = group
				payload["owner_id"] = owner
			}
			payload["project_id"] = a.ProjectID
			payload["alert_id"] = a.ID
			payload["incident_id"] = a.IncidentID
			payload["link"] = caseLink(a.ProjectID, a.IncidentID, a.ID)
			payload["event"] = event
			payload["state"] = a.State
			payload["incident_status"] = state
			if a.Fingerprint != "" {
				payload["fingerprint"] = a.Fingerprint
			}
			b, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			row.PayloadJSON = string(b)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		base.Status = "skipped"
		base.Reason = "no_matching_channel"
		if event == "claim" || event == "close" {
			base.Reason = "receipt_only"
		}
		if routes.policy.ExternalOnly {
			base.Reason = "external_only"
		}
		if mute != 0 {
			base.Status = "silenced"
			base.Reason = "maintenance"
			base.SilenceID = mute
		}
		rows = []model.AlertDelivery{base}
	}
	return rows, nil
}

func (s *Service) planNotifications(ctx context.Context, alerts []*model.AlertInstance, change *model.IncidentEvent) {
	if len(alerts) == 0 {
		return
	}
	var origin time.Time
	if change != nil {
		origin = change.CreatedAt
	}
	s.planAt(ctx, alerts, change, origin)
}

func (s *Service) planAt(ctx context.Context, alerts []*model.AlertInstance, change *model.IncidentEvent, origin time.Time) {
	project := alerts[0].ProjectID
	now := s.now()
	routes, err := s.routes(ctx, project, now)
	if err == nil && !origin.IsZero() && origin.Before(now) {
		var earlier []model.AlertSilence
		earlier, err = s.rules.SilencesAt(ctx, project, origin)
		if err == nil {
			routes.silences = append(routes.silences, earlier...)
		}
	}
	ids := make([]uint64, 0, len(alerts))
	var records []model.AlertDelivery
	if err == nil {
		for _, a := range alerts {
			if project == 0 || a.ProjectID != project {
				err = errors.New("mixed project batch")
				break
			}
			planned, e := s.plans(ctx, a, change, routes, now)
			if e != nil {
				err = e
				break
			}
			ids = append(ids, a.ID)
			records = append(records, planned...)
		}
	}
	if err == nil {
		err = s.rules.StageDeliveries(ctx, records, change)
	}
	if err != nil {
		// Never send an unrecorded or unscoped notice on a read/write error.
		s.queueRecord(alertIDs(alerts), "notification planning failed", false)
		return
	}
	run := func(jobctx context.Context) {
		for start := 0; start < len(ids); start += 100 {
			if err := s.processDeliveries(jobctx, ids[start:min(start+100, len(ids))]); err != nil {
				if jobctx.Err() == nil {
					s.queueRecord(ids, "notification dispatch deferred", false)
				}
				return
			}
		}
	}
	if s.notifyAsync && s.queue != nil {
		s.ensureNotifyQueue()
		s.queue.enqueue(notifyJob{run: run})
		return
	}
	run(ctx)
}

type deliveryGroup struct {
	project, channel, rule, single      uint64
	group, environment, severity, event string
}

func (s *Service) finishDelivery(ctx context.Context, d *model.AlertDelivery, status, reason string) error {
	now := s.now()
	d.Status = status
	d.Reason = reason
	d.NextAt = nil
	if status == "failed" && d.Attempts < resolveNotifyQueueOptions().Attempts {
		next := now.Add(time.Duration(1<<min(d.Attempts, 5)) * time.Second)
		d.Status = "retry"
		d.NextAt = &next
	}
	return s.rules.EndDelivery(ctx, d, now)
}

func (s *Service) processDeliveries(ctx context.Context, alertIDs []uint64) error {
	now := s.now()
	rows, err := s.rules.DueDeliveries(ctx, now, alertIDs, 200)
	if err != nil {
		return err
	}
	// Aggregate only already selected and authorized recipients. The project,
	// destination, group, environment, severity, rule and event must all agree.
	groups := map[deliveryGroup][]*model.AlertDelivery{}
	var order []deliveryGroup
	for j := range rows {
		d := &rows[j]
		key := deliveryGroup{project: d.ProjectID, channel: d.ChannelID, environment: d.Environment, group: d.GroupName, event: d.Event}
		if s.notifyAsync && s.notifyAggregate && !d.StatusOnly && d.Event == "firing" {
			var fields struct {
				RuleID   uint64 `json:"rule_id"`
				Severity string `json:"severity"`
			}
			if json.Unmarshal([]byte(d.PayloadJSON), &fields) == nil {
				key.rule, key.severity = fields.RuleID, fields.Severity
			}
		}
		if key.rule == 0 {
			key.single = d.ID
		}
		if groups[key] == nil {
			order = append(order, key)
		}
		groups[key] = append(groups[key], d)
	}
	for _, k := range order {
		var claimed []*model.AlertDelivery
		var dest *model.AlertChannel
		routes, err := s.routes(ctx, k.project, s.now())
		if err != nil {
			return err
		}
		for _, d := range groups[k] {
			ok, err := s.rules.ClaimDelivery(ctx, d, s.now())
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			// Read the latest state after acquiring the lease. A different
			// replica may have sent a newer update while we waited for it.
			ch, mute, err := s.dispatchRoute(ctx, routes, d)
			if err != nil {
				// No HTTP call has been made for this group yet. Release
				// the leases for a short retry on transient read failures.
				for _, unsent := range append(claimed, d) {
					again := s.now().Add(5 * time.Second)
					unsent.Status, unsent.Reason, unsent.NextAt = "pending", "route_unavailable", &again
					err = errors.Join(err, s.rules.EndDelivery(ctx, unsent, s.now()))
				}
				return err
			}
			switch {
			case ch == nil:
				reason := "route_changed"
				if d.Reason == "superseded" {
					reason = d.Reason
				}
				err = s.finishDelivery(ctx, d, "skipped", reason)
			case mute != 0:
				d.SilenceID = mute
				err = s.finishDelivery(ctx, d, "silenced", "maintenance")
			default:
				dest = ch
				claimed = append(claimed, d)
			}
			if err != nil {
				return err
			}
		}
		if len(claimed) == 0 {
			continue
		}
		payload, err := deliveryBody(claimed)
		if err == nil {
			err = (channelNotifier{channel: dest}).Notify(ctx, payload)
		}
		state, reason := "sent", ""
		if err != nil {
			state, reason = "failed", "channel_error"
			if strings.Contains(err.Error(), "rate limited") {
				reason = "rate_limited"
			}
		}
		for _, d := range claimed {
			if err = s.finishDelivery(ctx, d, state, reason); err != nil {
				return err
			}
		}
	}
	return nil
}

func deliveryBody(rows []*model.AlertDelivery) ([]byte, error) {
	if len(rows) == 0 {
		return nil, errors.New("empty delivery")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rows[0].PayloadJSON), &payload); err != nil {
		return nil, err
	}
	if payload == nil {
		return nil, errors.New("empty payload")
	}
	if len(rows) == 1 {
		payload["delivery_id"] = rows[0].ID
		return json.Marshal(payload)
	}

	// The first alert's identity, evidence and deep link never describe the
	// entire group. Only retain shared fields, even if a rule was edited
	// between attempts. Preserve a stable delivery ID for every item since
	// a retry may be regrouped or delivered individually.
	shared := make(map[string]any)
	for _, key := range []string{"project_id", "rule_id", "rule_name", "source", "kind", "severity", "threshold", "group_name", "event", "state"} {
		if v, ok := payload[key]; ok {
			shared[key] = v
		}
	}
	ids := make([]uint64, 0, len(rows))
	receipts := make([]uint64, 0, len(rows))
	links := make([]string, 0, len(rows))
	for i, d := range rows {
		if d.StatusOnly || d.ProjectID != rows[0].ProjectID || d.ChannelID != rows[0].ChannelID {
			return nil, errors.New("incompatible delivery group")
		}
		if i > 0 {
			var next map[string]any
			if err := json.Unmarshal([]byte(d.PayloadJSON), &next); err != nil {
				return nil, err
			}
			for k, v := range shared {
				if !reflect.DeepEqual(next[k], v) {
					delete(shared, k)
				}
			}
		}
		ids = append(ids, d.AlertID)
		receipts = append(receipts, d.ID)
		links = append(links, caseLink(d.ProjectID, d.IncidentID, d.AlertID))
	}
	shared["alert_ids"] = ids
	shared["delivery_ids"] = receipts
	shared["count"] = len(ids)
	shared["links"] = links
	shared["link"] = caseLink(rows[0].ProjectID, 0, 0)
	shared["summary"] = fmt.Sprintf("同一规则命中 %d 个目标，按告警编号查看各自证据", len(ids))
	return json.Marshal(shared)
}

func (s *Service) startDutyWorker(ctx context.Context, logger Logger) <-chan struct{} {
	done := make(chan struct{})
	async.GoSafeLabeled("alert-duty", func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		prune := s.now().Add(time.Hour)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.recoverRoutes(ctx); err != nil {
					logger.Warn("incident routing recovery failed", "error", err.Error())
				}
				if err := s.EscalateDue(ctx); err != nil {
					logger.Warn("incident escalation failed", "error", err.Error())
				}
				if err := s.processDeliveries(ctx, nil); err != nil {
					logger.Warn("notification recovery failed", "error", err.Error())
				}
				if now := s.now(); !now.Before(prune) {
					prune = now.Add(time.Hour)
					if days := s.cfg().RetentionDays; days > 0 {
						if err := s.rules.PruneDeliveries(ctx, now.AddDate(0, 0, -days)); err != nil {
							logger.Warn("prune notification history failed", "error", err.Error())
						}
					}
				}
			}
		}
	})
	return done
}

// recoverRoutes closes the crash window before the first queue insert. The
// signal and its event share a transaction. Old events cannot resurrect a
// resolved alert or an obsolete assignment.
func (s *Service) recoverRoutes(ctx context.Context) error {
	now := s.now()
	for cursor := uint64(0); ; {
		rows, err := s.rules.DueRoutes(ctx, now, cursor)
		if err != nil {
			return err
		}
		for j := range rows {
			e := &rows[j]
			cursor = e.ID
			if e.AlertID != 0 {
				a, err := s.rules.GetInstance(ctx, e.AlertID)
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				if a != nil && a.ProjectID == e.ProjectID && (a.State == e.Action || e.Action == "opened" && (a.State == model.AlertStateFiring || a.State == model.AlertStateDiagnosing)) {
					s.planAt(ctx, []*model.AlertInstance{a}, nil, e.CreatedAt)
					continue
				}
			} else {
				i, err := s.rules.Incident(ctx, e.ProjectID, e.IncidentID)
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				if err == nil && i.GroupName == e.GroupName && i.OwnerID == e.OwnerID && (i.Status == "open" && e.Action != "close" || i.Status == "closed" && e.Action == "close") {
					s.notifyDutyChange(ctx, i, e)
					continue
				}
			}
			if err := s.rules.FinishRoute(ctx, e.ID); err != nil {
				return err
			}
		}
		if len(rows) < 100 {
			return nil
		}
	}
}

func effectiveGroup(i *model.Incident, p *model.DutyPolicy) string {
	switch i.AssignmentSource {
	case "project", "ambiguous", "external":
		return p.DefaultGroup
	default:
		return i.GroupName
	}
}

// dispatchRoute is evaluated immediately before each destination, including
// retries and lease takeovers. A prior destination may have blocked for seconds.
func (s *Service) dispatchRoute(ctx context.Context, r *routeSet, d *model.AlertDelivery) (*model.AlertChannel, uint64, error) {
	a, err := s.rules.GetInstance(ctx, d.AlertID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if a.ProjectID != d.ProjectID || a.IncidentID != d.IncidentID || a.Environment != d.Environment {
		return nil, 0, nil
	}
	if d.Event == model.AlertStateFiring && a.State != model.AlertStateFiring && a.State != model.AlertStateDiagnosing {
		return nil, 0, nil
	}
	if a.IncidentID != 0 {
		i, err := s.rules.Incident(ctx, d.ProjectID, d.IncidentID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, nil
		}
		if err != nil {
			return nil, 0, err
		}
		if i.Status == "merged" || effectiveGroup(i, r.policy) != d.GroupName {
			return nil, 0, nil
		}
		if raw, change := strings.CutPrefix(d.EventKey, "change-"); change {
			eventID, err := strconv.ParseUint(raw, 10, 64)
			if err != nil || eventID == 0 {
				return nil, 0, nil
			}
			newer, err := s.rules.NewerDutyRoute(ctx, d, eventID)
			if err != nil {
				return nil, 0, err
			}
			if newer {
				d.Reason = "superseded"
				return nil, 0, nil
			}
		}
		// A terminal signal may need to reach a receiver even after the
		// human case was closed or reopened. Retain the signal's identity
		// and timing, but never re-emit an outdated incident disposition.
		if d.Event == model.AlertStateClosed || d.Event == model.AlertStateResolved {
			if d.Event != a.State {
				d.Reason = "superseded"
				return nil, 0, nil
			}
			var fields map[string]json.RawMessage
			if json.Unmarshal([]byte(d.PayloadJSON), &fields) != nil || fields == nil {
				return nil, 0, nil
			}
			fields["incident_status"], _ = json.Marshal(i.Status)
			if !d.StatusOnly {
				fields["owner_id"], _ = json.Marshal(i.OwnerID)
			}
			raw, err := json.Marshal(fields)
			if err != nil {
				return nil, 0, err
			}
			d.PayloadJSON = string(raw)
		}
		if i.Status == "closed" && d.Event != "close" && d.Event != "closed" && d.Event != "resolved" || i.Status == "open" && d.Event == "close" {
			return nil, 0, nil
		}
		if (d.Event == "transfer" || d.Event == "escalate") && i.OwnerID != 0 {
			return nil, 0, nil
		}
		if d.Event == "assign" || d.Event == "claim" {
			var data struct {
				Owner uint64 `json:"owner_id"`
			}
			if !d.StatusOnly && (json.Unmarshal([]byte(d.PayloadJSON), &data) != nil || data.Owner != i.OwnerID) {
				return nil, 0, nil
			}
		}
	}
	for _, ch := range r.channels {
		if ch.ID != d.ChannelID || ch.StatusOnly != d.StatusOnly || !r.allows(ch, a, d.GroupName, d.Event) {
			continue
		}
		if !ch.StatusOnly {
			return ch, r.silence(a, d.GroupName), nil
		}
		return ch, 0, nil
	}
	return nil, 0, nil
}
