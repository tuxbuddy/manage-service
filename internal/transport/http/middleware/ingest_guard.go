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
				c.Header("Retry-After", "1")
				c.Header("X-Manage-Ingest", "refused")
				resp.Fail(ctx, c, apperrors.New(apperrors.CodeServiceUnavailable, "memory pressure: batch not accepted; retry later"))
				c.Abort()
				return
			}
			defer release()
		}
		c.Next(ctx)
	}
}
