package k8s

import (
	"encoding/json"
	"github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"strings"
	"testing"
)

func TestArkInventory(t *testing.T) {
	s, a := setup(t)
	report := sampleReport()
	report.Node.Labels["internal"] = "do-not-export"
	if _, err := s.Ingest(t.Context(), a.ID, report); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"read", "admin", "agents:read", "agents:observe"} {
		ctx := auth.WithServiceAccount(t.Context(), &model.ServiceAccount{Scopes: scope, ProjectID: a.ProjectID})
		if _, err := s.ArkInventory(ctx, a.ProjectID); err == nil {
			t.Fatal("unauthorized", scope)
		}
	}
	ctx := auth.WithServiceAccount(t.Context(), &model.ServiceAccount{Scopes: auth.ScopeReadK8s, ProjectID: a.ProjectID})
	if _, err := s.ArkInventory(ctx, a.ProjectID+1); err == nil {
		t.Fatal("cross project")
	}
	snap, err := s.ArkInventory(ctx, a.ProjectID)
	if err != nil || snap.Total != 2 {
		t.Fatalf("bad snapshot %#v %v", snap, err)
	}
	raw, _ := json.Marshal(snap)
	if strings.Contains(string(raw), "do-not-export") || strings.Contains(string(raw), "nginx") {
		t.Fatal("raw metadata exposed")
	}
	for _, x := range snap.Items {
		if x.HostUUID != a.AgentUUID || x.AgentID != a.ID || x.ReportedAt.IsZero() {
			t.Fatal(x)
		}
	}
}
