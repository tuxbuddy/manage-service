package event

import (
	"context"
	"fmt"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// A finish time is recorded before commit, and PostgreSQL's now() can
// even be the start of the transaction. Keep normal polling responsive:
// look back on every poll and revisit older windows incrementally. No
// unbounded in-memory event log or source-table mutations are required.
const recentWindow = 2 * time.Minute

type terminalRepair struct {
	seed    time.Time
	through time.Time
	afterID uint64
	source  int
	next    time.Time
}

// before returns the lower bound of the normal poll. Never cross the
// watcher's boot boundary or move it forward after an unsuccessful scan.
func (r *terminalRepair) before(watermark time.Time) time.Time {
	if r.seed.IsZero() || watermark.Before(r.seed) {
		*r = terminalRepair{seed: watermark}
	}
	floor := watermark.Add(-recentWindow)
	if floor.Before(r.seed) {
		return r.seed
	}
	return floor
}

// Recheck a single page per tick. A fixed upper bound lets each sweep
// finish under sustained traffic. Keep the cursor on failure and revisit
// the entire post-boot interval on each new sweep: a lower ID may only
// become visible after a page has already been read.
func (w *Watcher) repairPage(ctx context.Context, repo *dao.EventRepository, scan *subscriptionScan,
	sources []terminalSource, floor, now time.Time) error {
	r := &w.repair
	if !floor.After(r.seed) || now.Before(r.next) || w.bus.direct.Len() == 0 {
		return nil
	}
	if r.through.IsZero() {
		r.through = floor
	}
	source := sources[r.source]
	rows, err := source.page(ctx, dao.TerminalWindow{Since: r.seed, Through: r.through, AfterID: r.afterID})
	if err != nil {
		return err
	}
	events := make([]Event, 0, len(rows))
	for _, row := range rows {
		ev := source.event(row)
		if !w.emitted.contains(ev.ID) {
			events = append(events, ev)
		}
	}
	// Historical repair is only for durable Webhooks, never SSE replay.
	if err := w.recoverEvents(ctx, repo, scan, events, false); err != nil {
		return err
	}
	if len(rows) == dao.TerminalPageSize {
		r.afterID = rows[len(rows)-1].ID
	} else {
		r.afterID = 0
		r.source++
	}
	var complete time.Time
	if r.source == len(sources) {
		complete = r.through
		r.through = time.Time{}
		r.source = 0
		r.next = now.Add(30 * time.Second)
	}
	localWatches.recordPage(complete)
	return nil
}

// Recover only matches that have no pending, dead or confirmed receipt.
// Do not enroll a subscription created or edited after the task finished.
// Missing rows are counted locally; another replica can win the insert.
func (w *Watcher) recoverEvents(ctx context.Context, repo *dao.EventRepository, s *subscriptionScan, events []Event, recent bool) error {
	if len(events) == 0 {
		return nil
	}
	if err := s.load(ctx, repo); err != nil {
		return err
	}
	var existing map[dao.DeliveryKey]struct{}
	if len(s.filters) > 0 {
		ids := make([]string, 0, len(events))
		for _, ev := range events {
			ids = append(ids, ev.ID)
		}
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		keys, err := repo.DeliveryKeys(readCtx, ids)
		cancel()
		if err != nil {
			return fmt.Errorf("%w: check existing deliveries: %w", errDeliveryWrite, err)
		}
		existing = keys
	}
	queued := map[string]bool{}
	matches := 0
	eligible := func(ev Event, sub uint64, created, updated time.Time) bool {
		if created.After(ev.Time) || updated.After(ev.Time) {
			return false
		}
		if _, ok := existing[dao.DeliveryKey{EventID: ev.ID, SubscriptionID: sub}]; ok {
			return false
		}
		queued[ev.ID] = true
		matches++
		return true
	}
	wake, err := s.saveFiltered(ctx, repo, events, eligible)
	if err != nil {
		return err
	}
	if matches > 0 {
		localWatches.recordLate(matches, !recent)
	}
	var publish []Event
	if recent {
		for _, ev := range events {
			// Once the FIFO has evicted entries the lack of a local ID no
			// longer proves a new SSE event. A missing receipt is independent
			// evidence. Never churn the FIFO by replaying a large old page.
			if !queued[ev.ID] && w.emitted.size() >= emittedMaxEntries {
				continue
			}
			if w.emitted.add(ev.ID) {
				publish = append(publish, ev)
			}
		}
	}
	s.notify(publish, wake)
	return nil
}
