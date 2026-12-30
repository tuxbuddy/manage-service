package ops

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func pollFixture(t *testing.T) (*Service, *gorm.DB, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: filepath.Join(t.TempDir(), "pull.db")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	g := db.GetDB()
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	if err := g.AutoMigrate(&model.Agent{}, &model.OpsTask{}, &model.OpsTaskTarget{}); err != nil {
		t.Fatal(err)
	}
	old := lastOpsReap.Swap(time.Now().Add(time.Hour).Unix())
	t.Cleanup(func() { lastOpsReap.Store(old) })
	agent := &model.Agent{AgentUUID: "poll-a", ProjectID: 4, Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := g.Create(agent).Error; err != nil {
		t.Fatal(err)
	}
	return &Service{agents: dao.NewAgentRepository(), tasks: dao.NewOpsTaskRepository()}, g, agent
}

func pollTarget(t *testing.T, g *gorm.DB, id uint64, status string) *model.OpsTaskTarget {
	t.Helper()
	task := &model.OpsTask{ProjectID: 4, Action: model.OpsActionConfigFetch, Status: model.OpsTaskPending, AttemptID: 3, PayloadJSON: `{"timeout_sec":81}`}
	if err := g.Create(task).Error; err != nil {
		t.Fatal(err)
	}
	target := &model.OpsTaskTarget{AgentID: id, TaskID: task.ID, Status: status, AttemptID: 3}
	if err := g.Create(target).Error; err != nil {
		t.Fatal(err)
	}
	return target
}

func TestOpsPullSingleLookupWhenIdle(t *testing.T) {
	svc, g, a := pollFixture(t)
	pollTarget(t, g, a.ID, model.OpsTargetSent)
	other := &model.Agent{AgentUUID: "poll-b", ProjectID: a.ProjectID, Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := g.Create(other).Error; err != nil {
		t.Fatal(err)
	}
	pollTarget(t, g, other.ID, model.OpsTargetPending)
	var statements []string
	var builtOnly int
	if err := g.Callback().Query().After("gorm:query").Register("test:ops_pull_queries", func(q *gorm.DB) {
		// GORM also invokes Query while building a nested SELECT. DryRun
		// statements never reach the database driver.
		if q.DryRun {
			builtOnly++
			return
		}
		statements = append(statements, q.Statement.SQL.String())
	}); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		out, err := svc.Pull(t.Context(), a.ID, 5)
		if err != nil || len(out) != 0 {
			t.Fatalf("expected no work, got %v %v", out, err)
		}
		if payload, err := json.Marshal(out); err != nil || string(payload) != "[]" {
			t.Fatalf("wire result %s err=%v", payload, err)
		}
	}
	t.Logf("Dry-run subqueries built = %d", builtOnly)
	t.Logf("SQL reads per 4 idle polls = %d", len(statements))
	if len(statements) != 4 {
		t.Fatalf("idle polls issued %d reads, want 4", len(statements))
	}
	for _, q := range statements {
		sql := strings.ToUpper(q)
		if !strings.Contains(sql, "EXISTS") || !strings.Contains(sql, "OPS_TASK_TARGETS") || strings.Contains(sql, "SELECT *") {
			t.Fatalf("unexpected lookup %s", q)
		}
	}
}

func TestOpsPullRechecksPresenceAndAccess(t *testing.T) {
	svc, g, a := pollFixture(t)
	ctx := t.Context()
	empty, err := svc.Pull(ctx, a.ID, 0)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("initial poll %v %v", empty, err)
	}
	task := pollTarget(t, g, a.ID, model.OpsTargetPending)
	for _, change := range []map[string]any{
		{"status": model.AgentStatusBlocked},
		{"status": model.AgentStatusAllowed, "agent_installed": false},
	} {
		if err := g.Model(a).Updates(change).Error; err != nil {
			t.Fatal(err)
		}
		if got, err := svc.Pull(ctx, a.ID, 5); err == nil || apperrors.GetErrorCode(err) != apperrors.CodeForbidden || len(got) != 0 {
			t.Fatalf("access not enforced %v %v", got, err)
		}
	}
	if got, err := svc.Pull(ctx, a.ID+200, 5); err == nil || apperrors.GetErrorCode(err) != apperrors.CodeNotFound || len(got) != 0 {
		t.Fatalf("missing node %v %v", got, err)
	}
	if err := g.Model(a).Update("agent_installed", true).Error; err != nil {
		t.Fatal(err)
	}
	got, err := svc.Pull(ctx, a.ID, 5)
	if err != nil || len(got) != 1 || got[0].TargetID != task.ID || got[0].TaskID != task.TaskID || got[0].AttemptID != 3 || got[0].TimeoutSec != 81 {
		t.Fatalf("pending target not seen %v %v", got, err)
	}
	if again, err := svc.Pull(ctx, a.ID, 5); err != nil || len(again) != 0 {
		t.Fatalf("duplicate task %v %v", again, err)
	}
}

func TestOpsPullContendedLeaseAndLimit(t *testing.T) {
	first, g, a := pollFixture(t)
	second := &Service{agents: dao.NewAgentRepository(), tasks: dao.NewOpsTaskRepository()}
	want := map[uint64]bool{}
	for range 7 {
		want[pollTarget(t, g, a.ID, model.OpsTargetPending).ID] = true
	}
	begin := make(chan struct{})
	results := make(chan []*AgentTask, 12)
	var group sync.WaitGroup
	for i := range cap(results) {
		group.Add(1)
		go func(s *Service) {
			defer group.Done()
			<-begin
			items, err := s.Pull(t.Context(), a.ID, 2)
			if err != nil || len(items) > 2 {
				t.Errorf("lease %v %v", items, err)
			}
			results <- items
		}([]*Service{first, second}[i%2])
	}
	close(begin)
	group.Wait()
	close(results)
	check := func(items []*AgentTask) {
		for _, q := range items {
			if !want[q.TargetID] {
				t.Fatalf("repeated or wrong task %d", q.TargetID)
			}
			delete(want, q.TargetID)
		}
	}
	for items := range results {
		check(items)
	}
	for i := 0; i < 5 && len(want) > 0; i++ {
		items, err := first.Pull(t.Context(), a.ID, 2)
		if err != nil {
			t.Fatal(err)
		}
		check(items)
	}
	if len(want) != 0 {
		t.Fatalf("missed pending tasks %v", want)
	}
}

func TestOpsPullReportsCompletedResultsOnly(t *testing.T) {
	s, g, a := pollFixture(t)
	b := ingestguard.OpsPullSnapshot()
	if _, err := s.Pull(t.Context(), a.ID, 2); err != nil {
		t.Fatal(err)
	}
	pollTarget(t, g, a.ID, model.OpsTargetPending)
	pollTarget(t, g, a.ID, model.OpsTargetPending)
	if rows, err := s.Pull(t.Context(), a.ID, 2); err != nil || len(rows) != 2 {
		t.Fatalf("items %v %v", rows, err)
	}
	if _, err := s.Pull(t.Context(), a.ID+20, 2); err == nil {
		t.Fatal("missing node allowed")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Pull(canceled, a.ID, 2); err == nil {
		t.Fatal("cancel treated as empty")
	}
	after := ingestguard.OpsPullSnapshot()
	if after.Idle-b.Idle != 1 || after.WithTasks-b.WithTasks != 1 || after.Targets-b.Targets != 2 || after.EmptyAfterLookup != b.EmptyAfterLookup {
		t.Fatalf("service result stats before=%+v after=%+v", b, after)
	}
}

func TestOpsPullNoFalseEmptyOnReadError(t *testing.T) {
	s, g, a := pollFixture(t)
	b := ingestguard.OpsPullSnapshot()
	var rejected atomic.Bool
	if err := g.Callback().Query().Before("gorm:query").Register("test:fail_ops_lookup", func(q *gorm.DB) {
		if rejected.CompareAndSwap(false, true) {
			_ = q.AddError(errors.New("synthetic read failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Pull(t.Context(), a.ID, 2); err == nil || apperrors.GetErrorCode(err) != apperrors.CodeDBError || len(got) > 0 {
		t.Fatalf("read failed %v %v", got, err)
	}
	if ingestguard.OpsPullSnapshot() != b {
		t.Fatal("counted failed request")
	}
	lastOpsReap.Store(0)
	if _, err := s.Pull(t.Context(), a.ID, 2); err != nil {
		t.Fatal(err)
	}
	if lastOpsReap.Load() == 0 {
		t.Fatal("idle poll skipped due reconciliation")
	}
}
