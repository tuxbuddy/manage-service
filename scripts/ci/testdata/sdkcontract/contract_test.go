// This package lives under testdata so go mod tidy in the server cannot
// import the independently versioned SDK. Run via scripts/ci/check-sdk.sh.
package sdkcontract

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	nns "github.com/oekit/nns/client"
	"github.com/oekit/registry"

	agenthandler "github.com/tuxbuddy/manage-service/gen/http/handler/agent"
	commandhandler "github.com/tuxbuddy/manage-service/gen/http/handler/command"
	projecthandler "github.com/tuxbuddy/manage-service/gen/http/handler/project"
	repohandler "github.com/tuxbuddy/manage-service/gen/http/handler/repository"
	"github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	"github.com/tuxbuddy/manage-service/internal/transport/http/parity"
	"github.com/tuxbuddy/manage-service/internal/transport/rpcserver"
	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	"github.com/tuxbuddy/manage-service/sdk/rpc"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	return l
}

func waitReady(t *testing.T, addr string, done <-chan error) {
	t.Helper()
	for start := time.Now(); time.Since(start) < 5*time.Second; {
		select {
		case err := <-done:
			t.Fatalf("server exited: %v", err)
		default:
		}
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not become ready")
}

func TestSDKContract(t *testing.T) {
	ctx := t.Context()
	must(t, db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}))
	t.Cleanup(func() { _ = db.Close() })
	must(t, db.AutoMigrate())
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{JWTSecret: "unit-test-only", TokenTTLHours: 1, AdminInitialPassword: "sdk-test-only"}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	accounts := auth.NewService()
	_, err := accounts.EnsureAdmin(ctx)
	must(t, err)
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	must(t, err)
	p := &model.Project{Name: "sdk", OwnerID: admin.ID}
	must(t, dao.NewProjectRepository().Create(ctx, p))
	a := &model.Agent{ProjectID: p.ID, ClusterID: 9, Hostname: "agent-one", IP: "192.0.2.1", OSFamily: "deb", AgentUUID: "agent-one", AgentVersion: "1.2.3", AgentInstalled: true, Arch: "aarch64",
		LastSeenAt: time.Now().Add(-5 * time.Second), Status: model.AgentStatusAllowed}
	must(t, dao.NewAgentRepository().Create(ctx, a))
	account, key, err := accounts.CreateServiceAccount(ctx, admin, auth.CreateServiceAccountInput{Name: "observer", ProjectID: p.ID, Scopes: []string{auth.ScopeObserveAgents}, TTLHours: 1})
	must(t, err)
	services.Init()
	// Hertz with the real middleware stack, generated inventory handler and SDK endpoint.
	httpListener := listen(t)
	h := server.New(server.WithListener(httpListener))
	h.Use(middleware.RequireAuth(accounts, nil))
	parity.RegisterAgentRuntime(h)
	parity.RegisterInstance(h)
	h.GET("/api/v1/projects", projecthandler.ListProjects)
	h.GET("/api/v1/agents", agenthandler.ListAgents)
	h.GET("/api/v1/agents/:agent_id", agenthandler.GetAgent)
	h.GET("/api/v1/repositories/:repository_id", repohandler.GetRepository)
	h.GET("/api/v1/repositories/:repository_id/tasks", repohandler.ListTasks)
	h.GET("/api/v1/command-actions/:action_id", commandhandler.GetCommandAction)
	httpDone := make(chan error, 1)
	go func() { httpDone <- h.Run() }()
	t.Cleanup(func() { _ = h.Close() })
	waitReady(t, httpListener.Addr().String(), httpDone)
	l := listen(t)
	port := l.Addr().(*net.TCPAddr).Port
	addr := l.Addr().String()
	must(t, l.Close())
	r, err := rpcserver.New(rpcserver.Options{Auth: accounts, Services: services.Get(), Config: &conf.Config{RPC: conf.RPCConfig{Enabled: true, Host: "127.0.0.1", Port: port}}})
	must(t, err)
	done := make(chan error, 1)
	go func() { done <- r.Server().Run() }()
	t.Cleanup(func() { _ = r.Server().Stop(); _ = r.Stop(context.Background()) })
	waitReady(t, addr, done)
	n := nns.New(nns.WithStaticInstances(rpc.DiscoveryName, []registry.Instance{{Service: rpc.DiscoveryName, IP: "127.0.0.1", Port: port}}))
	t.Cleanup(func() { _ = n.Close(context.Background()) })
	keyFile := filepath.Join(t.TempDir(), "api-key")
	must(t, os.WriteFile(keyFile, []byte(key+"\n"), 0600))
	keys := tuxbuddy.APIKeyFile(keyFile)
	hc, err := tuxbuddy.NewClient("http://"+httpListener.Addr().String(), tuxbuddy.WithLoopbackHTTP(), tuxbuddy.WithAPIKeySource(keys), tuxbuddy.WithMaxAttempts(2))
	must(t, err)
	rc, err := rpc.NewClient(rpc.WithNNS(n), rpc.WithAPIKeySource(keys))
	must(t, err)
	fixed, err := rpc.NewClient(rpc.WithAddress(addr), rpc.WithAPIKeySource(keys))
	must(t, err)
	t.Cleanup(func() { _ = rc.Close(); _ = fixed.Close() })
	clients := []tuxbuddy.Observer{hc, rc, fixed}
	plan := tuxbuddy.Plan{ProjectID: int64(p.ID), Targets: []tuxbuddy.Target{{AgentID: int64(a.ID), ClusterID: 9, Arch: "arm64", AgentUUID: a.AgentUUID}}}
	var first *tuxbuddy.Observation
	check := func(want error) {
		t.Helper()
		for i, c := range clients {
			result, err := tuxbuddy.Preflight(ctx, c, plan)
			if !errors.Is(err, want) {
				t.Fatalf("transport %d got %v want %v", i, err, want)
			}
			if err != nil {
				if result.ReadyAt(time.Now()) {
					t.Fatal("failure admitted")
				}
				continue
			}
			if !result.ReadyAt(time.Now()) || len(result.Results) != 1 {
				t.Fatal("unexpected blocked result")
			}
			obs := result.Results[0].Observed
			if first == nil {
				first = obs
			}
			if !reflect.DeepEqual(obs, first) {
				t.Fatal("HTTP / NNS / direct RPC observations differ")
			}
		}
	}
	check(nil)
	verifyIndependentBinaries(t, keyFile, port, httpListener.Addr().String(), p.ID, a.ID)
	readers := []reader{hc, rc, fixed}
	for _, c := range readers {
		if _, err := c.GetAgent(ctx, int64(p.ID), int64(a.ID)); !errors.Is(err, tuxbuddy.ErrForbidden) {
			t.Fatalf("narrow scope allowed inventory: %v", err)
		}
		if _, err := c.GetCommandAction(ctx, int64(p.ID), 1); !errors.Is(err, tuxbuddy.ErrForbidden) {
			t.Fatalf("narrow scope allowed execution logs: %v", err)
		}
	}
	plan.ProjectID++
	check(tuxbuddy.ErrForbidden)
	plan.ProjectID--
	plan.Targets[0].AgentID++
	check(tuxbuddy.ErrNotReady)
	plan.Targets[0].AgentID--
	_, next, err := accounts.RotateServiceAccount(ctx, admin, account.ID)
	must(t, err)
	check(tuxbuddy.ErrUnauthorized)
	must(t, os.WriteFile(keyFile, []byte(next), 0600))
	check(nil)
	must(t, accounts.RevokeServiceAccount(ctx, admin, account.ID))
	check(tuxbuddy.ErrUnauthorized)
	// #177 后全局 read 键不再合成超管位，而 agents:read 是独占 scope（不可
	// 与其他 scope 组合）。本键的职责是「传输面读契约」（HTTP/RPC/NNS 三通道
	// 一致性），范围语义已由 scopes_test 的三 facet 子测试覆盖——这里签发
	// admin 集成键（机器超管正规形态）保证读面可过。
	_, readKey, err := accounts.CreateServiceAccount(ctx, admin, auth.CreateServiceAccountInput{Name: "reader", Scopes: []string{auth.ScopeAdmin}, TTLHours: 1})
	must(t, err)
	must(t, os.WriteFile(keyFile, []byte(readKey), 0600))
	check(nil)
	verifyReads(t, readers, a)
	verifyScopes(t, accounts, admin, p, a, readers, keyFile, "http://"+httpListener.Addr().String())
}

// The workspace selects server dependencies, so also exercise both released
// client paths with separate binaries built from the SDK module alone.
func verifyIndependentBinaries(t *testing.T, keyFile string, port int, httpAddr string, projectID, agentID uint64) {
	t.Helper()
	project, agent := strconv.FormatUint(projectID, 10), strconv.FormatUint(agentID, 10)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	consumer, cli := os.Getenv("SDK_CONSUMER_BIN"), os.Getenv("SDK_PREFLIGHT_BIN")
	if consumer == "" || cli == "" {
		t.Fatal("run using scripts/ci/check-sdk.sh")
	}
	cmd := exec.CommandContext(ctx, consumer, strconv.Itoa(port), keyFile, project, agent)
	if err := cmd.Run(); err != nil {
		t.Fatalf("independent NNS client failed: %v", err)
	}
	cmd = exec.CommandContext(ctx, cli, "-loopback-http", "-project", project, "-agents", agent)
	cmd.Env = []string{"TUXBUDDY_URL=http://" + httpAddr, "TUXBUDDY_API_KEY_FILE=" + keyFile}
	data, err := cmd.Output()
	if err != nil || !strings.Contains(string(data), `"ready":true`) {
		t.Fatalf("independent command failed: %v", err)
	}
}
