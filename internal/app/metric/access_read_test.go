package metric

import (
	"context"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A metric report needs only three access fields. A query needs a fresh
// project membership check, even while the ingestion cache is warm.
func TestMetricNarrowAgentReads(t *testing.T) {
	svc, admin, p, a := setup(t)
	ResetMetricCachesForTest()
	t.Cleanup(ResetMetricCachesForTest)
	g := db.GetDB()
	if err := g.Model(a).Updates(map[string]any{
		"persistence_stats_json": strings.Repeat(" ", 128<<10) + "[]",
		"edge_status_json":       strings.Repeat(" ", 32<<10) + "{}",
	}).Error; err != nil {
		t.Fatal(err)
	}
	var cols [][]string
	if err := g.Callback().Query().After("gorm:query").Register("test:metric-projection", func(tx *gorm.DB) {
		if tx.Statement.Table == "agents" {
			names := slices.Clone(tx.Statement.Selects)
			slices.Sort(names)
			cols = append(cols, names)
		}
	}); err != nil {
		t.Fatal(err)
	}
	one := func(want ...string) {
		t.Helper()
		slices.Sort(want)
		if len(cols) != 1 || !slices.Equal(cols[0], want) {
			t.Errorf("agent selects %v, want one lookup of %v", cols, want)
		}
		cols = nil
	}
	sample := []Sample{{Metric: "load1", Value: 0.3}}
	if err := svc.Ingest(t.Context(), a.ID, sample); err != nil {
		t.Fatal(err)
	}
	one("agent_installed", "project_id", "status")
	if err := svc.Ingest(t.Context(), a.ID, sample); err != nil || len(cols) != 0 {
		t.Fatalf("warm report: lookups=%v err=%v", cols, err)
	}
	q := Query{ProjectID: p.ID, AgentID: a.ID, Metric: "load1"}
	if err := svc.authorizeQuery(t.Context(), admin, q); err != nil {
		t.Fatal(err)
	}
	one("project_id")
	if err := g.Model(a).Update("project_id", p.ID+1).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.authorizeQuery(t.Context(), admin, q); err == nil {
		t.Fatal("a cached report authorized a former project")
	}
	one("project_id")
	if err := g.Model(a).Update("project_id", p.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Delete(a).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.authorizeQuery(t.Context(), admin, q); err == nil {
		t.Fatal("deleted node authorized")
	}
	one("project_id")
	ResetMetricCachesForTest()
	if err := svc.Ingest(t.Context(), a.ID, sample); err == nil {
		t.Fatal("deleted node reported")
	}
	one("agent_installed", "project_id", "status")
}

func TestMetricAccessAndFailedLookup(t *testing.T) {
	svc, _, _, a := setup(t)
	ResetMetricCachesForTest()
	t.Cleanup(ResetMetricCachesForTest)
	g := db.GetDB()
	sample := []Sample{{Metric: "mem_usage", Value: 2}}
	for _, test := range []struct {
		status    string
		installed bool
		ok        bool
	}{
		{model.AgentStatusBlocked, true, false}, {model.AgentStatusAllowed, false, false}, {model.AgentStatusAllowed, true, true},
	} {
		if err := g.Model(a).Updates(map[string]any{"status": test.status, "agent_installed": test.installed}).Error; err != nil {
			t.Fatal(err)
		}
		ResetMetricCachesForTest()
		if test.ok {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := svc.Ingest(ctx, a.ID, sample); err == nil {
				t.Fatal("canceled request was accepted")
			}
			metricCache.mu.RLock()
			_, cached := metricCache.agents[a.ID]
			metricCache.mu.RUnlock()
			if cached {
				t.Fatal("failed read entered the cache")
			}
		}
		if err := svc.Ingest(t.Context(), a.ID, sample); (err == nil) != test.ok {
			t.Fatalf("access %+v: %v", test, err)
		}
	}
	var n int64
	if err := g.Model(&model.MetricSample{}).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("saved rows=%d err=%v", n, err)
	}
}
