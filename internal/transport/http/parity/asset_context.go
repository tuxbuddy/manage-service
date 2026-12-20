package parity

import (
	"context"
	"encoding/json"

	"github.com/cloudwego/hertz/pkg/app"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

func assetContext(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "private, no-store")
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	if _, machine := authsvc.ServiceAccountFrom(ctx); machine {
		resp.Fail(ctx, c, apperrors.Forbidden("user session required"))
		return
	}
	pid, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	single := c.Param("agent_id") != ""
	var batch struct {
		IDs []uint64 `json:"agent_ids"`
	}
	if single {
		id, e := pathID(c, "agent_id")
		if e != nil {
			resp.Fail(ctx, c, e)
			return
		}
		batch.IDs = []uint64{id}
	} else if len(c.Request.Body()) > 4096 || json.Unmarshal(c.Request.Body(), &batch) != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid agent_ids"))
		return
	}
	rows, err := S().Agent.AssetContexts(ctx, user, pid, batch.IDs)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if single {
		if len(rows) == 0 {
			resp.Fail(ctx, c, apperrors.NotFound("instance not found"))
			return
		}
		resp.Success(c, rows[0])
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}
