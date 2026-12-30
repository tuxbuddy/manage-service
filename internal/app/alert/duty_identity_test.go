package alert

import (
	"errors"
	"testing"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestDutyAccountScopeAndHumanMembershipAreIndependent(t *testing.T) {
	s, _, _, _, p, n, _ := setup(t)
	// setup installs an isolated config for the duration of this test. Match
	// its storage setting to the actual in-memory database used below.
	conf.GlobalConfig.Database.Driver = "sqlite"
	member := dutyUser(t, p.ID, "shift-member")
	a := dutyAlert(t, s, n, "disk_util")
	denied := func(t *testing.T, err error) {
		t.Helper()
		var business *apperrors.AppError
		if !errors.As(err, &business) || business.BizCode != apperrors.CodeForbidden {
			t.Fatalf("want forbidden, got %v", err)
		}
	}
	for _, scope := range []string{authsvc.ScopeRead, authsvc.ScopeWrite, authsvc.ScopeReadAgents, authsvc.ScopeReadRepositories, authsvc.ScopeObserveAgents, authsvc.ScopeCommandStatus} {
		t.Run(scope, func(t *testing.T) {
			account := &model.ServiceAccount{ID: member.ID, Name: "asset", Scopes: scope}
			if scope != authsvc.ScopeRead && scope != authsvc.ScopeWrite {
				account.ProjectID = p.ID
			}
			ctx := authsvc.WithServiceAccount(t.Context(), account)
			actor, _ := authsvc.ServiceAccountPrincipal(account)
			view, err := s.TelemetryStatus(ctx, actor, p.ID)
			denied(t, err)
			if view != nil {
				t.Error("unexpected replica view")
			}
			policy, err := s.Duty(ctx, actor, p.ID)
			denied(t, err)
			if policy != nil {
				t.Error("unexpected duty policy")
			}
			rows, total, err := s.ListIncidents(ctx, actor, p.ID, "open", 1, 20)
			denied(t, err)
			if len(rows) != 0 || total != 0 {
				t.Error("unexpected incident list")
			}
			receipts, err := s.EventReceipts(ctx, actor, p.ID, 0, "")
			denied(t, err)
			if receipts != nil {
				t.Error("unexpected event receipts")
			}
		})
	}
	t.Run("admin-reads-no-personal-queue", func(t *testing.T) {
		account := &model.ServiceAccount{ID: member.ID, Name: "maintenance", Scopes: authsvc.ScopeAdmin}
		ctx := authsvc.WithServiceAccount(t.Context(), account)
		actor, _ := authsvc.ServiceAccountPrincipal(account)
		view, err := s.TelemetryStatus(ctx, actor, p.ID)
		noDutyError(t, err)
		if view.AuditWrites == nil || view.OpsPull == nil || view.EventWatch == nil ||
			view.Rollup == nil || view.Histograms == nil || view.HostReplay == nil || view.SQLiteWrites == nil {
			t.Fatalf("missing administrator counters for %q", view.Store.Storage)
		}
		// Memory admission exists only when a cgroup limit was detected.
		// SQLite has no per-lane external connection pool.
		if (view.Ingest == nil) != (ingestguard.Snapshot() == nil) || view.Traffic != nil {
			t.Fatal("administrator status differs from the active guards")
		}
		_, err = s.EventReceipts(ctx, actor, p.ID, 0, "")
		noDutyError(t, err)
		_, _, err = s.ListIncidents(ctx, actor, p.ID, "mine", 1, 20)
		denied(t, err)
		_, err = s.Act(ctx, actor, p.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
		denied(t, err)
	})
	t.Run("member-claims", func(t *testing.T) {
		ctx := t.Context()
		rows, total, err := s.ListIncidents(ctx, member, p.ID, "open", 1, 20)
		noDutyError(t, err)
		if len(rows) != 1 || total != 1 {
			t.Fatalf("personal list: %d of %d", len(rows), total)
		}
		row, err := s.Act(ctx, member, p.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
		noDutyError(t, err)
		if row.OwnerID != member.ID {
			t.Fatal("member claim not recorded")
		}
		_, err = s.EventReceipts(ctx, member, p.ID, 0, "")
		denied(t, err)
	})
}
