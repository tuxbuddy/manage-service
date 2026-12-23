package rpcserver

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/transmeta"
	"github.com/oekit/kitex/kitexmeta"

	"github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	"github.com/tuxbuddy/manage-service/internal/transport/http/parity"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi/manageservice"
	"github.com/tuxbuddy/manage-service/rpcx"
)

func TestAgentObservationsBothTransports(t *testing.T) {
	ctx := t.Context()
	env := startParityEnv(t)
	middleware.ResetServiceAccountLimitersForTest()
	parity.RegisterAgentRuntime(env.engine)
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	p := &model.Project{Name: "observers", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	repo := dao.NewAgentRepository()
	heartbeat := time.Now().Add(-time.Second)
	a := &model.Agent{
		AgentUUID: "observed", ProjectID: p.ID, ClusterID: 7, Hostname: "private-host", IP: "10.0.0.1",
		AgentInstalled: true, Status: model.AgentStatusAllowed, Arch: "arm64", AgentVersion: "1.0", LastSeenAt: heartbeat,
	}
	if err := repo.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	sa, key, err := env.auth.CreateServiceAccount(ctx, admin, authsvc.CreateServiceAccountInput{
		Name: "delivery-observer", Scopes: []string{authsvc.ScopeObserveAgents}, ProjectID: p.ID, TTLHours: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpGet := func(path string, want int) []byte {
		t.Helper()
		rec := ut.PerformRequest(env.engine.Engine, http.MethodGet, path, nil, ut.Header{Key: middleware.APIKeyHeader, Value: key})
		if rec.Code != want {
			t.Fatalf("%s: got %d want %d: %s", path, rec.Code, want, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	pid, id := strconv.FormatUint(p.ID, 10), strconv.FormatUint(a.ID, 10)
	prefix := middleware.AgentObservationPath + "?project_id=" + pid + "&agent_ids="
	path := prefix + "1," + id + ",999999"
	raw := httpGet(path, 200)
	var body struct {
		Code int                       `json:"code"`
		Data agent.ObservationSnapshot `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	snap := body.Data
	if body.Code != 0 || snap.SchemaVersion != 1 || snap.ProjectID != int64(p.ID) || snap.ObservedAt < heartbeat.Unix() || len(snap.Items) != 1 {
		t.Fatalf("unexpected HTTP snapshot %s", raw)
	}
	row := snap.Items[0]
	if row.ID != int64(a.ID) || row.AgentUUID != a.AgentUUID || row.ClusterID != 7 || row.LastSeenAt != heartbeat.Unix() || !row.AgentInstalled || !row.Online || row.Arch != a.Arch || row.Status != a.Status {
		t.Fatalf("unexpected HTTP item %+v", row)
	}
	for _, s := range []string{"private-host", a.IP, "maintainer", "auth_token", "persistence_stats", key} {
		if strings.Contains(string(raw), s) {
			t.Fatal("response includes a private field")
		}
	}
	httpGet("/api/v1/agents", 403)
	httpGet(middleware.AgentObservationPath+"?project_id=99999&agent_ids="+id, 403)
	for _, q := range []string{"", "0", "-1", id + "," + id, "1,", "1&project_id=" + pid, "1&agent_ids=2", "9223372036854775808", strings.Repeat("1,", 100) + "2"} {
		httpGet(prefix+q, 400)
	}
	// Use a real TTHeader client with the same opt-in as the SDK, keeping
	// the pre-existing rpcx tests on the original error channel.
	opts, err := rpcx.NewOptions("127.0.0.1:"+itoa(env.port), 5*time.Second, rpcx.WithAPIKey(key))
	if err != nil {
		t.Fatal(err)
	}
	cli, err := manageservice.NewClient(rpcx.DiscoveryName, append(rpcx.ClientOptions(opts), client.WithMetaHandler(transmeta.ClientTTHeaderHandler))...)
	if err != nil {
		t.Fatal(err)
	}
	ctx = kitexmeta.WithTransientMeta(ctx, "x-manage-biz-status", "1")
	requireCode := func(err error, code int) {
		t.Helper()
		biz, ok := kerrors.FromBizStatusError(err)
		if !ok || int(biz.BizStatusCode()) != code {
			t.Fatalf("want typed code %d, got %T %v", code, err, err)
		}
	}
	req := &manageapi.ObserveAgentsReq{ProjectId: int64(p.ID), AgentIds: []int64{1, int64(a.ID), 999999}}
	res, err := cli.ObserveAgents(ctx, req)
	if err != nil || res == nil || res.SchemaVersion != snap.SchemaVersion || res.ProjectId != snap.ProjectID || res.ObservedAt < heartbeat.Unix() || len(res.Items) != 1 {
		t.Fatalf("RPC snapshot: %+v %v", res, err)
	}
	r := res.Items[0]
	if r.Id != row.ID || r.ProjectId != row.ProjectID || r.ClusterId != row.ClusterID || r.AgentUuid != row.AgentUUID || r.Arch != row.Arch || r.AgentVersion != row.AgentVersion || r.Status != row.Status || r.AgentInstalled != row.AgentInstalled || r.Online != row.Online || r.LastSeenAt != row.LastSeenAt {
		t.Fatalf("RPC/HTTP divergence: %+v / %+v", r, row)
	}
	_, err = cli.ListAgents(ctx, &manageapi.ListAgentsReq{})
	requireCode(err, apperrors.CodeForbidden)
	_, err = cli.GetAgent(ctx, &manageapi.GetAgentReq{AgentId: int64(a.ID)})
	requireCode(err, apperrors.CodeForbidden)
	_, err = cli.RunCommand(ctx, &manageapi.RunCommandReq{})
	requireCode(err, apperrors.CodeForbidden)
	_, err = cli.ObserveAgents(ctx, &manageapi.ObserveAgentsReq{ProjectId: 99999, AgentIds: req.AgentIds})
	requireCode(err, apperrors.CodeForbidden)
	for _, ids := range [][]int64{nil, {0}, {1, 1}, {1, -1}, make([]int64, 101)} {
		_, err = cli.ObserveAgents(ctx, &manageapi.ObserveAgentsReq{ProjectId: int64(p.ID), AgentIds: ids})
		requireCode(err, apperrors.CodeBadRequest)
	}
	if err := repo.UpdateFields(ctx, a.ID, map[string]any{"project_id": p.ID + 1}); err != nil {
		t.Fatal(err)
	}
	if got, err := cli.ObserveAgents(ctx, req); err != nil || got == nil || len(got.Items) != 0 {
		t.Fatalf("project change: %+v %v", got, err)
	}
	if raw := httpGet(path, 200); !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("project change: %s", raw)
	}
	if err := env.auth.RevokeServiceAccount(ctx, admin, sa.ID); err != nil {
		t.Fatal(err)
	}
	httpGet(path, 401)
	_, err = cli.ObserveAgents(ctx, req)
	requireCode(err, apperrors.CodeUnauthorized)
}
