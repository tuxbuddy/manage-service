package event

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// subscriptionScan belongs to one poll only. Load narrow filters on the first
// candidate, outside the presence transaction. Never cache a failed result.
// The worker still checks that a subscription exists and is enabled at send time.
type subscriptionScan struct {
	bus     *Bus
	loaded  bool
	filters []*model.EventSubscription
}

func (s *subscriptionScan) load(ctx context.Context, repo *dao.EventRepository) error {
	if s.loaded || s.bus.direct.Len() == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	subs, err := repo.ListSubscriptionFilters(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errSubscriptionLookup, err)
	}
	s.loaded = true
	s.filters = subs
	return nil
}

// save writes one atomic batch. On replay, the unique key leaves delivered or
// leased rows untouched. Do not call handlers while a DB transaction is open.
func (s *subscriptionScan) save(ctx context.Context, repo *dao.EventRepository, events []Event) (bool, error) {
	return s.saveFiltered(ctx, repo, events, nil)
}

type deliveryFilter func(Event, uint64, time.Time, time.Time) bool

func (s *subscriptionScan) saveFiltered(ctx context.Context, repo *dao.EventRepository, events []Event, filter deliveryFilter) (bool, error) {
	if len(events) == 0 || len(s.filters) == 0 {
		return false, nil
	}
	stamp := time.Now().UTC()
	var rows []model.EventDelivery
	for _, ev := range events {
		var payload string
		for _, sub := range s.filters {
			if !MatchSubscription(sub.EventTypes, sub.ProjectID, ev) {
				continue
			}
			if filter != nil && !filter(ev, sub.ID, sub.CreatedAt, sub.UpdatedAt) {
				continue
			}
			if payload == "" {
				raw, err := json.Marshal(ev)
				if err != nil {
					return false, fmt.Errorf("%w: %w", errDeliveryWrite, err)
				}
				payload = string(raw)
			}
			rows = append(rows, model.EventDelivery{
				EventID: ev.ID, SubscriptionID: sub.ID, EventType: ev.Type, ProjectID: ev.ProjectID,
				Payload: payload, Status: model.EventDeliveryPending, NextAttemptAt: stamp,
			})
		}
	}
	if len(rows) == 0 {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := repo.InsertDeliveryBatch(ctx, rows); err != nil {
		return false, fmt.Errorf("%w: %w", errDeliveryWrite, err)
	}
	return true, nil
}

// A presence update or task page is visible to local listeners only after
// durable queue insertion. Other replicas may publish the same event locally.
func (s *subscriptionScan) notify(events []Event, wake bool) {
	if wake {
		s.bus.wake.Notify(struct{}{})
	}
	for _, ev := range events {
		s.bus.reg.Notify(ev)
	}
}

func (e *emittedSet) contains(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, seen := e.set[id]
	return seen
}

type terminalSource struct {
	page             func(context.Context, dao.TerminalWindow) ([]dao.TerminalRow, error)
	kind, key, field string
}

func (s terminalSource) event(row dao.TerminalRow) Event {
	id := ContentEventID(s.kind, s.key+":"+itoa(row.ID), row.Status)
	data := map[string]any{"status": row.Status, "project_id": row.ProjectID, s.field: row.ID}
	if row.AgentID != 0 {
		data["agent_id"] = row.AgentID
	}
	if row.Hostname != "" {
		data["hostname"] = row.Hostname
	}
	if row.Title != "" {
		data["title"] = row.Title
	}
	if row.Type != "" {
		data["task_type"] = row.Type
	}
	if s.kind == TypeTerminalCommand {
		data["batch_id"] = row.Ref
		data["attempt"] = row.Attempt
	}
	return Event{ID: id, Type: s.kind, ProjectID: row.ProjectID, Time: row.ChangedAt.UTC(), Data: data}
}

// Never advance the window past an unread page. IDs are strictly increasing
// inside this scan even if thousands of tasks have the same finish time.
func (w *Watcher) drain(ctx context.Context, repo *dao.EventRepository, scan *subscriptionScan,
	source terminalSource, window dao.TerminalWindow) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := source.page(ctx, window)
		if err != nil {
			return err
		}
		events := make([]Event, 0, len(rows))
		var late []Event
		for _, row := range rows {
			ev := source.event(row)
			if w.emitted.contains(ev.ID) {
				continue
			}
			if ev.Time.After(w.taskWatermark) {
				events = append(events, ev)
			} else {
				late = append(late, ev)
			}
		}
		if len(events) > 0 {
			if err := scan.load(ctx, repo); err != nil {
				return err
			}
			wake, err := scan.save(ctx, repo, events)
			if err != nil {
				return err
			}
			for _, ev := range events {
				w.emitted.add(ev.ID)
			}
			scan.notify(events, wake)
		}
		if err := w.recoverEvents(ctx, repo, scan, late, true); err != nil {
			return err
		}
		if len(rows) < dao.TerminalPageSize {
			return nil
		}
		window.AfterID = rows[len(rows)-1].ID
	}
}
