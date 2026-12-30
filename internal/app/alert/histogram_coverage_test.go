package alert

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestTelemetryReplicaCountersAreAdminOnly(t *testing.T) {
	s, _, _, admin, p, _, _ := setup(t)
	member := dutyUser(t, p.ID, "local-member")
	outsider := dutyUser(t, 0, "other-project")
	ctx := t.Context()
	view, err := s.TelemetryStatus(ctx, admin, p.ID)
	noDutyError(t, err)
	if view.AuditWrites == nil || view.AuditWrites.QueueCapacity != 8192 || view.EventWatch == nil || view.OpsPull == nil || view.Rollup == nil || view.Histograms == nil || view.PluginUploads == nil || view.PluginUploads.ReceiptSeconds != 600 || view.PluginUploads.ReceiptLimit != 64 || view.IncompleteWrites == nil || view.HeartbeatStorage == nil || view.HostReplay == nil {
		t.Fatal("missing administrator replica counters")
	}
	view, err = s.TelemetryStatus(ctx, member, p.ID)
	noDutyError(t, err)
	if view.AuditWrites != nil || view.EventWatch != nil || view.OpsPull != nil || view.Rollup != nil || view.Histograms != nil || view.Traffic != nil || view.PluginUploads != nil || view.IncompleteWrites != nil || view.HeartbeatStorage != nil || view.HostReplay != nil || view.SQLiteWrites != nil || view.Ingest != nil {
		t.Fatal("replica counters visible to project member")
	}
	_, err = s.EventReceipts(ctx, member, p.ID, 0, "")
	mustBeDenied(t, err)
	_, err = s.EventReceipts(ctx, outsider, p.ID, 0, "")
	mustBeDenied(t, err)
	_, err = s.TelemetryStatus(ctx, outsider, p.ID)
	mustBeDenied(t, err)
}

// A good-looking distribution cannot establish recovery when an older writer
// left another sample in the same window without all its cumulative buckets.
func TestHistogramIncompleteWindowCannotRecover(t *testing.T) {
	svc, _, sent, user, p, agent, clock := setup(t)
	svc.autoResolve = true
	ctx := context.Background()
	now := svc.now().UTC().Truncate(time.Second)
	(*clock)(now)
	rule, err := svc.CreateRule(ctx, user, p.ID, RuleInput{Name: "hist-p95", Source: "histogram", Kind: "sched.runqlat", Quantile: "p95", Threshold: 50, DurationSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	push := func(at time.Time, first uint64, n int) {
		t.Helper()
		row := &model.BPFHistogramSample{EventID: fmt.Sprintf("slice-%d", at.Unix()), AgentID: agent.ID, Kind: rule.Kind,
			TotalCount: 100, BucketCount: 2, Quality: model.BPFQualityValid, Unit: "microseconds", ObservedAt: at, IngestedAt: at}
		if err := db.GetDB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			b := &model.BPFHistogramBucket{SampleID: row.ID, AgentID: agent.ID, Kind: rule.Kind, LE: []float64{10, 100}[i], Count: []uint64{first, 100}[i], ObservedAt: at, IngestedAt: at}
			if err := db.GetDB().Create(b).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	// A 95th percentile exactly on the first bucket must not fire.
	push(now, 95, 2)
	mustRound(t, svc, 0)
	now = now.Add(70 * time.Second)
	(*clock)(now)
	push(now, 94, 2)
	mustRound(t, svc, 1)
	if a := latestAlert(t, ctx); a.Value != 100 || a.State != "firing" {
		t.Fatalf("bad breach %+v", a)
	}
	now = now.Add(70 * time.Second)
	push(now.Add(-time.Second), 35, 1)
	for i := 0; i < 2; i++ {
		(*clock)(now)
		push(now, 99, 2)
		mustRound(t, svc, 0)
		a := latestAlert(t, ctx)
		if a.State != "firing" || a.EvaluationStatus != evalInsufficient || a.MissRounds != 0 || sent.count() != 1 {
			t.Fatalf("incomplete window used for recovery %+v", a)
		}
		now = now.Add(10 * time.Second)
	}
	now = now.Add(70 * time.Second)
	for i := 0; i < 2; i++ {
		(*clock)(now)
		push(now, 96, 2)
		mustRound(t, svc, 0)
		now = now.Add(10 * time.Second)
	}
	if a := latestAlert(t, ctx); a.State != "resolved" || a.ResolutionReason != "observed" || sent.count() != 2 {
		t.Fatalf("clear samples did not recover: %+v", a)
	}
}
