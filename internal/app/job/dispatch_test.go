package job

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func createInspection(t *testing.T, s *Service, u *model.User, p uint64, policy model.JobPolicy) *ExecutionView {
	t.Helper()
	script, err := s.CreateScript(t.Context(), u, p, ScriptInput{Name: "audit", Interpreter: "sh", Content: "uptime\ndf -h"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.CreateExecution(t.Context(), u, p, ExecutionInput{ScriptID: script.ID, Selector: TargetSelector{All: true}, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func leaseResult(t *testing.T, s *Service, target ExecutionTargetView, status string) {
	t.Helper()
	ctx := t.Context()
	rows, err := s.ops.Pull(ctx, target.AgentID, 1)
	if err != nil || len(rows) != 1 || rows[0].TargetID != target.OpsTargetID {
		t.Fatalf("lease: %v %v", rows, err)
	}
	if status == "" {
		return
	}
	if err = s.ops.Report(ctx, target.AgentID, target.OpsTargetID, status, "", json.RawMessage(`{"exit_code":0,"stdout":"sample"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestOneHundredTargetsStopAtFailureLimit(t *testing.T) {
	s, u, p, _ := newJobTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC()
	agents := []model.Agent{}
	for i := 2; i < 100; i++ {
		name := fmt.Sprintf("host-%03d", i)
		agents = append(agents, model.Agent{ProjectID: p, AgentUUID: name, Hostname: name, Status: model.AgentStatusAllowed, AgentInstalled: true, LastSeenAt: now, RegisteredAt: now})
	}
	if err := db.GetDB().CreateInBatches(agents, 50).Error; err != nil {
		t.Fatal(err)
	}
	view := createInspection(t, s, u, p, model.JobPolicy{BatchSize: 40, Concurrency: 10, FailurePercent: 20})
	if len(view.Targets) != 100 {
		t.Fatal(len(view.Targets))
	}
	for wave := 1; wave <= 3; wave++ {
		n := 0
		for _, target := range view.Targets {
			if target.Wave != wave {
				continue
			}
			if target.TaskID == 0 {
				t.Fatal("missing task")
			}
			leaseResult(t, s, target, model.OpsTargetFailed)
			n++
		}
		if n != 10 {
			t.Fatalf("wave %d has %d targets", wave, n)
		}
		if err := s.AdvanceActive(ctx); err != nil {
			t.Fatal(err)
		}
		var err error
		view, err = s.GetExecution(ctx, u, p, view.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if view.Status != model.JobExecFailed || view.TargetFailed != 30 || view.TargetCanceled != 70 {
		t.Fatalf("unexpected stop %#v", view.JobExecution)
	}
	for _, r := range view.Targets[30:] {
		if r.TaskID != 0 || r.State != model.JobTargetCanceled {
			t.Fatal("side effect beyond failure limit")
		}
	}
}

func TestUnknownReadOnlyAndLateReceipt(t *testing.T) {
	s, u, p, _ := newJobTestEnv(t)
	ctx := t.Context()
	v := createInspection(t, s, u, p, model.JobPolicy{BatchSize: 1})
	first := v.Targets[0]
	leaseResult(t, s, first, "")
	if err := dao.NewOpsTaskRepository().MarkTarget(ctx, first.OpsTargetID, map[string]any{"status": model.OpsTargetUnknown}); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceActive(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := s.GetExecution(ctx, u, p, v.ID)
	if err != nil || v.Status != model.JobExecUnknown || v.Targets[1].TaskID != 0 {
		t.Fatal("unknown did not pause", v, err)
	}
	if _, err = s.RetryExecution(ctx, u, p, v.ID, "", ""); err == nil {
		t.Fatal("retried unknown")
	}
	if err = s.ops.Report(ctx, first.AgentID, first.OpsTargetID, "success", "late", json.RawMessage(`{"exit_code":0}`)); err != nil {
		t.Fatal(err)
	}
	v, err = s.GetExecution(ctx, u, p, v.ID)
	if err != nil || v.Targets[1].TaskID != 0 {
		t.Fatal("GET advanced execution")
	}
	if err = s.AdvanceActive(ctx); err != nil {
		t.Fatal(err)
	}
	v, err = s.GetExecution(ctx, u, p, v.ID)
	if err != nil || v.Targets[1].TaskID == 0 || v.TargetSuccess != 1 {
		t.Fatal("late receipt not reconciled", v, err)
	}
	leaseResult(t, s, v.Targets[1], model.OpsTargetDenied)
	if err = s.AdvanceActive(ctx); err != nil {
		t.Fatal(err)
	}
	v, err = s.GetExecution(ctx, u, p, v.ID)
	if err != nil || v.Targets[1].State != model.JobTargetDenied || v.Status != model.JobExecPartial {
		t.Fatal("denial lost")
	}
	if _, err = s.RetryExecution(ctx, u, p, v.ID, "", ""); err == nil {
		t.Fatal("retried denied target")
	}
}

func TestJobFailedSubsetAndRetry(t *testing.T) {
	s, u, p, _ := newJobTestEnv(t)
	ctx := t.Context()
	v := createInspection(t, s, u, p, model.JobPolicy{})
	leaseResult(t, s, v.Targets[0], "failed")
	leaseResult(t, s, v.Targets[1], "success")
	if err := s.AdvanceActive(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ops.Retry(ctx, u, v.Targets[0].TaskID); err == nil {
		t.Fatal("generic retry")
	}
	next, err := s.RetryExecution(ctx, u, p, v.ID, "", "")
	if err != nil || len(next.Targets) != 1 || next.Targets[0].AgentID != v.Targets[0].AgentID || next.Attempt != 2 {
		t.Fatal(next, err)
	}
	if _, err := s.RetryExecution(ctx, u, p, v.ID, "", ""); err == nil {
		t.Fatal("duplicate retry")
	}
}

func TestApprovalPolicySnapshotAndBypasses(t *testing.T) {
	s, u, p, ids := newJobTestEnv(t)
	ctx := t.Context()
	script, err := s.CreateScript(ctx, u, p, ScriptInput{Name: "change", Content: "printf approved", Interpreter: "sh", RiskLevel: "L0"})
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"patch_apply", "file_distribute", "reboot"} {
		if _, err := s.ops.Create(ctx, u, p, action, ids, json.RawMessage(`{}`)); err == nil {
			t.Fatal("generic bypass", action)
		}
	}
	if _, err := s.CreateExecution(ctx, u, p, ExecutionInput{ScriptID: script.ID}); err == nil {
		t.Fatal("empty targets expanded")
	}
	in := ExecutionInput{ScriptID: script.ID, Selector: TargetSelector{All: true}, Policy: model.JobPolicy{BatchSize: 1}}
	if _, err := s.CreateExecution(ctx, u, p, in); err == nil {
		t.Fatal("unclassified script without approval")
	}
	grant := ApprovalGrantInput{ScriptID: script.ID, Selector: in.Selector, Policy: in.Policy}
	cred, err := s.GrantApproval(ctx, u, p, grant)
	if err != nil {
		t.Fatal(err)
	}
	in.ApprovalToken = cred.Token
	bad := in
	bad.Policy.BatchSize = 2
	if _, err := s.CreateExecution(ctx, u, p, bad); err == nil || !strings.Contains(err.Error(), "params_mismatch") {
		t.Fatal("changed batch policy accepted", err)
	}
	bad = in
	bad.Selector = TargetSelector{AgentIDs: ids[:1]}
	if _, err := s.CreateExecution(ctx, u, p, bad); err == nil {
		t.Fatal("changed targets accepted")
	}
	v, err := s.CreateExecution(ctx, u, p, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateExecution(ctx, u, p, in); err == nil || !strings.Contains(err.Error(), "consumed") {
		t.Fatal("credential replay", err)
	}
	leaseResult(t, s, v.Targets[0], "success")
	if err := db.GetDB().Model(&model.Agent{}).Where("id=?", ids[1]).Update("agent_uuid", "new-machine").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceActive(ctx); err == nil {
		t.Fatal("dispatch after identity change")
	}
	v, err = s.GetExecution(ctx, u, p, v.ID)
	if err != nil || v.Targets[1].TaskID != 0 || v.Status != model.JobExecFailed {
		t.Fatal("identity changed", v, err)
	}
}

func TestMySQLConcurrentProgress(t *testing.T) {
	host := os.Getenv("MYSQL_TEST_HOST")
	database := os.Getenv("MYSQL_TEST_DATABASE")
	if host == "" || !strings.HasPrefix(database, "ops_test") {
		t.Skip("requires disposable ops_test* schema")
	}
	port, _ := strconv.Atoi(os.Getenv("MYSQL_TEST_PORT"))
	s, u, p, _ := newJobDB(t, &conf.DatabaseConfig{Driver: "mysql", Host: host, Port: port, User: os.Getenv("MYSQL_TEST_USER"), Password: os.Getenv("MYSQL_TEST_PASSWORD"), DBName: database, MaxOpenConns: 8})
	v := createInspection(t, s, u, p, model.JobPolicy{BatchSize: 1})
	leaseResult(t, s, v.Targets[0], "success")
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			errs <- s.advance(ctx, v.ID)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	if err := db.GetDB().Model(&model.OpsTask{}).Where("workflow=? AND workflow_id=?", "job", v.ID).Count(&n).Error; err != nil || n != 2 {
		t.Fatal("duplicate or missing tasks", n, err)
	}
}
