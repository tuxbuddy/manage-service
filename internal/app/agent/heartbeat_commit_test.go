package agent

import (
	"errors"
	"testing"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A successful SQL call can still have affected no rows. Neither an old
// observation nor an ignored write can establish a new throttle window.
func TestHeartbeatNeedsCommittedObservation(t *testing.T) {
	for _, scenario := range []string{"ignored", "deleted", "blocked", "newer"} {
		t.Run(scenario, func(t *testing.T) {
			svc := newTestService(t, 3*time.Minute)
			ctx := t.Context()
			reg, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
			if err != nil {
				t.Fatal(err)
			}
			id := reg.Agent.ID
			g := db.GetDB()
			stale := time.Now().UTC().Add(-5 * time.Minute)
			if err := g.Model(&model.Agent{}).Where("id = ?", id).Update("last_seen_at", stale).Error; err != nil {
				t.Fatal(err)
			}
			// Simulate a storage rule swallowing the statement or a concurrent
			// change after the read. RAISE(IGNORE) commits preceding changes.
			action := map[string]string{
				"ignored": "",
				"deleted": "DELETE FROM agents WHERE id=OLD.id;",
				"blocked": "UPDATE agents SET status='blocked' WHERE id=OLD.id;",
				"newer":   "UPDATE agents SET last_seen_at=datetime('now','+1 minute'),agent_version='newer' WHERE id=OLD.id;",
			}[scenario]
			if err := g.Exec("CREATE TRIGGER suppress_heartbeat BEFORE UPDATE OF last_seen_at ON agents WHEN NEW.agent_version='pending' BEGIN " + action + " SELECT RAISE(IGNORE); END").Error; err != nil {
				t.Fatal(err)
			}
			view, err := svc.Heartbeat(ctx, id, "pending", nil, nil, nil)
			if heartbeatAlreadyPersisted(ctx, id) {
				t.Error("a zero-row write installed a throttle marker")
			}
			if scenario == "newer" {
				if err != nil || view == nil || view.AgentVersion != "newer" || !view.LastSeenAt.After(time.Now()) {
					t.Error("late reply did not describe the newer stored observation")
				}
				return
			}
			if view != nil || err == nil {
				t.Error("received success for a heartbeat with no committed observation")
			}
			var business *apperrors.AppError
			expected := map[string]int{"ignored": apperrors.CodeDBError, "deleted": apperrors.CodeNotFound, "blocked": apperrors.CodeForbidden}
			if !errors.As(err, &business) || int(business.BizCode) != expected[scenario] {
				t.Errorf("unexpected result for %s: %v", scenario, err)
			}
			if scenario != "ignored" {
				return
			}
			if err := g.Exec("DROP TRIGGER suppress_heartbeat").Error; err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Heartbeat(ctx, id, "retry", nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			actual, err := svc.repo.GetByID(ctx, id)
			if err != nil || actual.AgentVersion != "retry" || !heartbeatAlreadyPersisted(ctx, id) {
				t.Error("the next real write did not establish a usable observation")
			}
		})
	}
}

func TestHeartbeatCachedReplyDoesNotRegress(t *testing.T) {
	svc := newTestService(t, 3*time.Minute)
	ctx := t.Context()
	reg, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Heartbeat(ctx, reg.ID, "prime", nil, nil, nil); err != nil || !heartbeatAlreadyPersisted(ctx, reg.ID) {
		t.Fatal("no throttle marker", err)
	}
	later := time.Now().UTC().Add(time.Minute)
	g := db.GetDB()
	if err = g.Model(&model.Agent{}).Where("id = ?", reg.ID).
		Updates(map[string]any{"last_seen_at": later, "agent_version": "newer"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, blocks := range []*HeartbeatBlocks{nil, mustParseBlocks(t, `{"edge":{"delayed":true}}`)} {
		reply, err := svc.Heartbeat(ctx, reg.ID, "older", blocks, nil, nil)
		if err != nil || !reply.LastSeenAt.Equal(later) || reply.AgentVersion != "newer" || reply.Edge != nil {
			t.Errorf("older reply after newer observation, changed=%t: %v", blocks != nil, err)
		}
	}
}

func TestHeartbeatConditionalWriteRejectsBlocked(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := t.Context()
	reg, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.repo.UpdateStatus(ctx, reg.ID, model.AgentStatusBlocked); err != nil {
		t.Fatal(err)
	}
	b := true
	result, err := svc.repo.Touch(ctx, reg.ID, time.Now().UTC(), "wrong", "[]", "{}", &b, nil)
	if err != nil || result.Applied {
		t.Errorf("write to blocked agent was accepted=%t err=%v", result.Applied, err)
	}
	row, err := svc.repo.GetByID(ctx, reg.ID)
	if err != nil || row.Status != model.AgentStatusBlocked || row.AgentVersion == "wrong" ||
		row.PersistenceStatsJSON != "" || row.EdgeStatusJSON != "" || row.TerminalEnabled != nil {
		t.Error("blocked asset was changed", err)
	}
}

func TestHeartbeatStorageEffects(t *testing.T) {
	svc := newTestService(t, 3*time.Minute)
	ctx := t.Context()
	item, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatal(err)
	}
	before := ingestguard.HeartbeatStorageSnapshot()
	call := func(id uint64, ok bool) {
		t.Helper()
		_, err := svc.Heartbeat(ctx, id, "v1", nil, nil, nil)
		if (err == nil) != ok {
			t.Fatalf("heartbeat success=%t err=%v", ok, err)
		}
	}
	g := db.GetDB()
	if err = g.Exec("CREATE TRIGGER omit_once BEFORE UPDATE OF last_seen_at ON agents BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
		t.Fatal(err)
	}
	call(item.ID, false)
	if err = g.Exec("DROP TRIGGER omit_once").Error; err != nil {
		t.Fatal(err)
	}
	call(item.ID, true)
	call(item.ID, true)
	if err = g.Model(&model.Agent{}).Where("id = ?", item.ID).Update("last_seen_at", time.Now().UTC().Add(time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	call(item.ID, true)
	if err = svc.repo.UpdateStatus(ctx, item.ID, model.AgentStatusBlocked); err != nil {
		t.Fatal(err)
	}
	call(item.ID, false)
	call(item.ID+1, false)
	after := ingestguard.HeartbeatStorageSnapshot()
	if after.Completed != before.Completed+6 || after.Written != before.Written+1 || after.Direct != before.Direct ||
		after.Reused != before.Reused+1 || after.Superseded != before.Superseded+1 ||
		after.Equivalent != before.Equivalent || after.Rejected != before.Rejected+2 ||
		after.Unconfirmed != before.Unconfirmed+1 || after.LastUnconfirmed == nil {
		t.Fatalf("storage outcomes inconsistent: before=%+v after=%+v", before, after)
	}
}
