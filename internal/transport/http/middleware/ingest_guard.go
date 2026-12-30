package middleware

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// IngestGuard runs after agent authentication on both listeners. A rejected
// batch has never reached a write handler. Heartbeats, reads and task acks
// retain their own path even when all bulk memory has been reserved.
func IngestGuard() app.HandlerFunc {
	return ingestGuard(ingestguard.Reserve)
}

func ingestGuard(reserve func(int64) (func(), bool)) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		path := c.FullPath()
		if string(c.Method()) == "POST" && (path == "/api/v1/agents/:agent_id/metrics" || path == "/api/v1/agents/:agent_id/plugin-data") {
			release, ok := reserve(int64(len(c.Request.Body())))
			if !ok {
				resp.Fail(ctx, c, apperrors.RefusedIngest("memory pressure: batch not accepted; retry later", nil))
				c.Abort()
				return
			}
			defer release()
		}
		c.Next(ctx)
	}
}

// AgentTraffic is placed after authentication and the memory reservation.
// Only the four short routes below are limited. Task reports, streams,
// interactive sessions and console queries never enter these queues.
func AgentTraffic() app.HandlerFunc {
	return agentTraffic(ingestguard.CurrentTraffic())
}

func agentTraffic(guard *ingestguard.Traffic) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if guard == nil {
			c.Next(ctx)
			return
		}
		var class ingestguard.TrafficClass
		switch string(c.Method()) + " " + c.FullPath() {
		case "POST /api/v1/agents/:agent_id/metrics", "POST /api/v1/agents/:agent_id/plugin-data":
			class = ingestguard.Upload
		case "POST /api/v1/agents/:agent_id/heartbeat":
			class = ingestguard.Heartbeat
		case "GET /api/v1/agents/:agent_id/ops-tasks":
			class = ingestguard.TaskPull
		default:
			c.Next(ctx)
			return
		}
		release, ok := guard.Enter(ctx, class)
		if !ok {
			if class == ingestguard.Upload {
				resp.Fail(ctx, c, apperrors.RefusedIngest("upload capacity exhausted; batch not accepted", nil))
			} else {
				// Only this gate can confirm a heartbeat was refused before
				// dispatch. An upstream 503 or a failed write is ambiguous.
				if class == ingestguard.Heartbeat && ctx.Err() == nil {
					c.Response.Header.Set("X-Manage-Heartbeat", "refused")
				}
				c.Response.Header.Set("Retry-After", "1")
				resp.Fail(ctx, c, apperrors.New(apperrors.CodeServiceUnavailable, "agent request capacity exhausted"))
			}
			c.Abort()
			return
		}
		defer release()
		c.Next(ctx)
	}
}
