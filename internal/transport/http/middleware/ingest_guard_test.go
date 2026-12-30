package middleware

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
)

func TestIngestPressureRefusesBeforeWriteAndLeavesControlRoutesOpen(t *testing.T) {
	h := server.New()
	var attempts, writes, control, held int
	h.Use(ingestGuard(func(n int64) (func(), bool) {
		attempts++
		if n != 4 {
			t.Fatalf("body: %d", n)
		}
		if attempts <= 2 {
			return nil, false
		}
		held++
		return func() { held-- }, true
	}))
	save := func(_ context.Context, c *app.RequestContext) {
		if held != 1 {
			t.Fatal("no reservation")
		}
		writes++
		c.Status(201)
	}
	next := func(_ context.Context, c *app.RequestContext) { control++; c.Status(200) }
	const route = "/api/v1/agents/:agent_id/"
	h.POST(route+"metrics", save)
	h.POST(route+"plugin-data", save)
	h.GET(route+"plugin-data", next)
	h.POST(route+"heartbeat", next)
	h.GET(route+"ops-tasks", next)
	h.POST(route+"ops-tasks/:id/ack", next)
	for _, path := range []string{"metrics", "plugin-data"} {
		r := ut.PerformRequest(h.Engine, "POST", "/api/v1/agents/9/"+path+"?batch=1", &ut.Body{Body: strings.NewReader("null"), Len: 4})
		if r.Code != 503 || string(r.Result().Header.Peek("X-Manage-Ingest")) != "refused" || string(r.Result().Header.Peek("Retry-After")) != "1" || writes != 0 || held != 0 {
			t.Fatalf("invalid backpressure: %d writes=%d held=%d", r.Code, writes, held)
		}
	}
	for _, q := range [][2]string{{"GET", "plugin-data"}, {"GET", "ops-tasks"}, {"POST", "heartbeat"}, {"POST", "ops-tasks/1/ack"}} {
		r := ut.PerformRequest(h.Engine, q[0], "/api/v1/agents/9/"+q[1], nil)
		if r.Code != 200 {
			t.Fatalf("%v: %d", q, r.Code)
		}
	}
	for _, path := range []string{"metrics", "plugin-data"} {
		r := ut.PerformRequest(h.Engine, "POST", "/api/v1/agents/9/"+path, &ut.Body{Body: strings.NewReader("null"), Len: 4})
		if r.Code != 201 || held != 0 {
			t.Fatal("reservation did not drain")
		}
	}
	if attempts != 4 || writes != 2 || control != 4 {
		t.Fatalf("attempts=%d writes=%d control=%d", attempts, writes, control)
	}
}
