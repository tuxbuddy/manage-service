package agent

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A failed update used to occupy the entire throttle window. A healthy
// retry would return success while the database still showed the old state.
func TestHeartbeatRetryAfterRollback(t *testing.T) {
	for _, backend := range []string{"local", "redis"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "redis" {
				startTestRedis(t, 14)
			}
			svc := newTestService(t, 3*time.Minute)
			ctx := t.Context()
			registered, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
			if err != nil {
				t.Fatal(err)
			}
			id := registered.Agent.ID
			g := db.GetDB()
			if err = g.Model(&model.Agent{}).Where("id = ?", id).Update("last_seen_at", time.Now().UTC().Add(-5*time.Minute)).Error; err != nil {
				t.Fatal(err)
			}
			if err = g.Exec("CREATE TRIGGER fail_heartbeat BEFORE UPDATE OF last_seen_at ON agents BEGIN SELECT RAISE(ABORT,'temporary failure'); END").Error; err != nil {
				t.Fatal(err)
			}
			if _, err = svc.Heartbeat(ctx, id, "first", nil, nil); err == nil {
				t.Fatal("expected rollback")
			}
			if err = g.Exec("DROP TRIGGER fail_heartbeat").Error; err != nil {
				t.Fatal(err)
			}
			started := time.Now().UTC()
			yes := true
			if _, err = svc.Heartbeat(ctx, id, "retry", nil, &yes); err != nil {
				t.Fatal(err)
			}
			var actual model.Agent
			if err = g.First(&actual, id).Error; err != nil {
				t.Fatal(err)
			}
			if actual.AgentVersion != "retry" || actual.LastSeenAt.Before(started) || actual.TerminalEnabled == nil || !*actual.TerminalEnabled {
				t.Fatalf("retry acknowledged but left stale heartbeat, version=%q", actual.AgentVersion)
			}
			if _, err = svc.Heartbeat(ctx, id, "throttled", nil, nil); err != nil {
				t.Fatal(err)
			}
			if err = g.First(&actual, id).Error; err != nil || actual.AgentVersion != "retry" {
				t.Fatalf("lost success throttle: %q %v", actual.AgentVersion, err)
			}
		})
	}
}

func TestHeartbeatDelayedWriteCannotRewindAgent(t *testing.T) {
	svc := newTestService(t, 3*time.Minute)
	ctx := t.Context()
	registered, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id := registered.Agent.ID
	late := time.Now().UTC()
	newest := late.Add(time.Minute)
	yes, no := true, false
	if err = svc.repo.Touch(ctx, id, newest, "latest", "fresh", "edge", &yes); err != nil {
		t.Fatal(err)
	}
	if err = svc.repo.Touch(ctx, id, late, "stale", "old", "late", &no); err != nil {
		t.Fatal(err)
	}
	var actual model.Agent
	if err = db.GetDB().First(&actual, id).Error; err != nil {
		t.Fatal(err)
	}
	if actual.AgentVersion != "latest" || !actual.LastSeenAt.Equal(newest) || actual.TerminalEnabled == nil || !*actual.TerminalEnabled ||
		actual.PersistenceStatsJSON != "fresh" || actual.EdgeStatusJSON != "edge" {
		t.Fatalf("delayed write replaced newer heartbeat, version=%q", actual.AgentVersion)
	}
}

func TestHeartbeatStaleDatabaseOverridesMarker(t *testing.T) {
	for _, backend := range []string{"local", "redis"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "redis" {
				startTestRedis(t, 14)
			}
			svc := newTestService(t, 3*time.Minute)
			ctx := t.Context()
			res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
			if err != nil {
				t.Fatal(err)
			}
			id := res.Agent.ID
			if _, err = svc.Heartbeat(ctx, id, "before", nil, nil); err != nil {
				t.Fatal(err)
			}
			if !heartbeatAlreadyPersisted(ctx, id) {
				t.Fatal("missing success marker")
			}
			// A restored database can be older than a valid Redis marker.
			g := db.GetDB()
			if err = g.Model(&model.Agent{}).Where("id = ?", id).Update("last_seen_at", time.Now().UTC().Add(-5*time.Minute)).Error; err != nil {
				t.Fatal(err)
			}
			if _, err = svc.Heartbeat(ctx, id, "after", nil, nil); err != nil {
				t.Fatal(err)
			}
			var actual model.Agent
			if err = g.First(&actual, id).Error; err != nil || actual.AgentVersion != "after" || time.Since(actual.LastSeenAt) > time.Minute {
				t.Fatalf("stale row was skipped, version=%q error=%v", actual.AgentVersion, err)
			}
			rememberHeartbeat(ctx, id+1, 0)
			rememberHeartbeat(ctx, id+2, -time.Minute)
			if heartbeatAlreadyPersisted(ctx, id+1) || heartbeatAlreadyPersisted(ctx, id+2) {
				t.Fatal("expired mark became permanent")
			}
		})
	}
}
