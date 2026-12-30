package metric

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

func TestRollupSegmentStatusAndCancellation(t *testing.T) {
	var m rollupMonitor
	if r := m.read(); r.Mode != "starting" || r.Active || r.Last != nil {
		t.Fatal(r)
	}
	m.setMode("lease")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan struct{})
	next := time.Now().Add(-time.Minute)
	go func() {
		defer close(done)
		runRollupSegment(ctx, &m, &next, time.Hour, func() []string {
			close(entered)
			<-ctx.Done()
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("takeover waited for another full period")
	}
	if r := m.read(); r.Mode != "lease" || !r.Active || !r.Running || r.Last != nil {
		t.Fatal(r)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("worker ignored cancellation")
	}
	r := m.read()
	if r.Active || r.Running || r.Interrupted != 1 || r.Completed+r.Failed != 0 || r.Last == nil || r.Last.Outcome != "interrupted" || r.Last.EndedAt.IsZero() {
		t.Fatal("lost lease reported a completed cycle", r)
	}
	m.setMode("per_replica")
	m.observe(t.Context(), func() []string { return nil })
	after := m.read()
	if after.Completed != 1 || after.Interrupted != 1 || after.Mode != "per_replica" || after.Last.Outcome != "completed" || r.Last.Outcome != "interrupted" {
		t.Fatal(after)
	}
}

func TestRollupInitialDelayAndLeaseLoss(t *testing.T) {
	var m rollupMonitor
	m.setMode("lease")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	calls := 0
	next := time.Now().Add(time.Hour)
	runRollupSegment(ctx, &m, &next, time.Hour, func() []string { calls++; return nil })
	if calls != 0 || m.read().Active || m.read().Last != nil {
		t.Fatal("a canceled standby ran or invented a completed check")
	}
}

func TestRollupFailureIsScopedAndRecoverable(t *testing.T) {
	svc, _, _, _ := setup(t)
	var m rollupMonitor
	m.setMode("lease")
	m.active(true)
	// Fail only cleanup. Successful aggregation must not hide the failure.
	database := db.GetDB()
	fail := true
	if err := database.Callback().Delete().Before("gorm:delete").Register("test:purge", func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "metric_rollups" {
			_ = tx.AddError(errors.New("private database detail"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	run := func() []string { return svc.checkRollup(t.Context(), nopLogger{}) }
	m.observe(t.Context(), run)
	r := m.read()
	if r.Failed != 1 || r.Completed != 0 || r.Last == nil || r.Last.Outcome != "failed" || !slices.Equal(r.Last.FailedStages, []string{"purge_300", "purge_3600"}) {
		t.Fatalf("unexpected status %+v %+v", r, r.Last)
	}
	b, err := json.Marshal(r)
	if err != nil || strings.Contains(string(b), "private") {
		t.Fatal("unexpected status payload")
	}
	r.Last.FailedStages[0] = "changed"
	if m.read().Last.FailedStages[0] != "purge_300" {
		t.Fatal("reader mutated the published snapshot")
	}
	fail = false
	m.observe(t.Context(), run)
	r = m.read()
	if r.Last.Outcome != "completed" || r.Failed != 1 || r.Completed != 1 || len(r.Last.FailedStages) != 0 {
		t.Fatal("stale failure or missing counter", r)
	}
}

func TestRollupLeaseAndSingleReplicaModes(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		mode := "per_replica"
		if enabled {
			mode = "lease"
		}
		t.Run(mode, func(t *testing.T) {
			svc, _, _, _ := setup(t)
			conf.GlobalConfig.Coordination.Enabled = enabled
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				svc.RunRollup(ctx, nopLogger{})
			}()
			defer func() { cancel(); <-done }()
			until := time.Now().Add(15 * time.Second)
			for {
				st := RollupWorkerSnapshot()
				if st.Active {
					if st.Mode != mode || st.Running {
						t.Fatal("wrong mode or startup delay", st)
					}
					break
				}
				if time.Now().After(until) {
					t.Fatal("no rollup worker", st)
				}
				time.Sleep(time.Millisecond * 10)
			}
			var held int64
			if err := db.GetDB().Table("leader_leases").Where("name = ?", "metric-rollup").Count(&held).Error; err != nil || (held == 1) != enabled {
				t.Fatal("coordination setting ignored", held, err)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("worker did not exit")
			}
			if st := RollupWorkerSnapshot(); st.Active || st.Running || st.Mode != "stopped" {
				t.Fatal(st)
			}
		})
	}
}
