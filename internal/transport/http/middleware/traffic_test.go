package middleware

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
)

type unusedConnector struct{ driver.Connector }

func TestAgentTrafficBudgetsSharedAcrossListeners(t *testing.T) {
	pool := sql.OpenDB(unusedConnector{})
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close test pool: %v", err)
		}
	}()
	pool.SetMaxOpenConns(4)
	ingestguard.ConfigureTraffic(pool, "sqlite")
	if ingestguard.CurrentTraffic() != nil {
		t.Fatal("sqlite must keep its own writer queue")
	}
	ingestguard.ConfigureTraffic(pool, "mysql")
	defer ingestguard.ConfigureTraffic(nil, "")
	guard := ingestguard.CurrentTraffic()
	if guard == nil {
		t.Fatal("missing limits")
	}
	const path = "/api/v1/agents/:agent_id/"
	const url = "/api/v1/agents/9/"
	called := 0
	handler := func(_ context.Context, c *app.RequestContext) { called++; c.Status(201) }
	register := func() *server.Hertz {
		h := server.New()
		h.Use(AgentTraffic())
		for _, s := range []string{"heartbeat", "metrics", "plugin-data", "ops-tasks/:id/ack"} {
			h.POST(path+s, handler)
		}
		h.GET(path+"ops-tasks", handler)
		h.GET(path+"metrics", handler)
		return h
	}
	a, b := register(), register()
	for _, test := range []struct {
		class           ingestguard.TrafficClass
		blocked, method string
		other           string
		marker          string
	}{
		{ingestguard.Upload, "plugin-data", "POST", "heartbeat", "refused"},
		{ingestguard.Heartbeat, "heartbeat", "POST", "metrics", ""},
		{ingestguard.TaskPull, "ops-tasks", "GET", "plugin-data", ""},
	} {
		hold, ok := guard.Enter(t.Context(), test.class)
		if !ok {
			t.Fatal("unavailable lane")
		}
		prior := called
		r := ut.PerformRequest(b.Engine, test.method, url+test.blocked+"?p=1", nil)
		if r.Code != 503 || called != prior || string(r.Result().Header.Peek("X-Manage-Ingest")) != test.marker || string(r.Result().Header.Peek("Retry-After")) != "1" {
			t.Fatalf("%s status %d dispatch %d", test.blocked, r.Code, called-prior)
		}
		want := ""
		if test.class == ingestguard.Heartbeat {
			want = "refused"
		}
		if got := string(r.Result().Header.Peek("X-Manage-Heartbeat")); got != want {
			t.Fatalf("%s heartbeat refusal header %q, want %q", test.blocked, got, want)
		}
		for _, q := range []struct{ method, path string }{{"POST", test.other}, {"POST", "ops-tasks/5/ack"}, {"GET", "metrics"}} {
			if r := ut.PerformRequest(a.Engine, q.method, url+q.path, nil); r.Code != 201 {
				t.Fatal(q.path, r.Code)
			}
		}
		hold()
		if r := ut.PerformRequest(b.Engine, test.method, url+test.blocked, nil); r.Code != 201 || len(r.Result().Header.Peek("X-Manage-Heartbeat")) != 0 {
			t.Fatal("failed to resume")
		}
	}
	snapshot := guard.Snapshot()
	if snapshot.Upload.TimedOut != 1 || snapshot.Heartbeat.TimedOut != 1 || snapshot.Pull.TimedOut != 1 {
		t.Fatalf("%+v", snapshot)
	}
}

func TestHeartbeatAfterDispatchHasNoAdmissionReceipt(t *testing.T) {
	pool := sql.OpenDB(unusedConnector{})
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close test pool: %v", err)
		}
	}()
	pool.SetMaxOpenConns(4)
	ingestguard.ConfigureTraffic(pool, "postgres")
	defer ingestguard.ConfigureTraffic(nil, "")
	h := server.New()
	h.Use(AgentTraffic())
	var called int
	h.POST("/api/v1/agents/:agent_id/heartbeat", func(_ context.Context, c *app.RequestContext) {
		called++
		c.Header("Retry-After", "1")
		c.JSON(503, map[string]any{"code": 1007, "message": "unavailable"})
	})
	response := ut.PerformRequest(h.Engine, "POST", "/api/v1/agents/9/heartbeat", nil)
	if response.Code != 503 || called != 1 || len(response.Result().Header.Peek("X-Manage-Heartbeat")) != 0 {
		t.Fatal("a response from the handler must never confirm a pre-dispatch refusal")
	}
	lane := ingestguard.CurrentTraffic().Snapshot().Heartbeat
	if lane.Active != 0 || lane.Waiting != 0 || lane.TimedOut != 0 || lane.Full != 0 ||
		lane.Timing.HandlerFinished != 1 || lane.Timing.WaitFinished != 0 {
		t.Fatalf("handler failure leaked capacity or counted as a refusal: %+v", lane)
	}
}
