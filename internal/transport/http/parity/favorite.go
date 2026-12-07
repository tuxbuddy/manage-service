package parity

import (
	"context"
	"encoding/json"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func RegisterFavorite(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/favorites", listFavorites)
	g.PUT("/favorites", upsertFavorite)
	g.DELETE("/favorites/all", deleteAllFavorites)
	g.DELETE("/favorites", deleteFavorite)
}

func listFavorites(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	rows, err := dao.NewFavoriteRepository().List(ctx, user.ID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		var value any
		_ = json.Unmarshal([]byte(row.ValueJSON), &value)
		out = append(out, map[string]any{"page_key": row.PageKey, "value": value})
	}
	resp.Success(c, map[string]any{"list": out})
}

func upsertFavorite(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		PageKey string          `json:"page_key"`
		Value   json.RawMessage `json:"value"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if req.PageKey == "" {
		resp.BadRequest(c, "page_key is required")
		return
	}
	value := string(req.Value)
	if value == "" {
		value = "{}"
	}
	if err := dao.NewFavoriteRepository().Upsert(ctx, &model.UserFavorite{
		UserID: user.ID, PageKey: req.PageKey, ValueJSON: value,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func deleteFavorite(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	pageKey := c.Query("page_key")
	if pageKey == "" {
		resp.BadRequest(c, "page_key is required")
		return
	}
	if err := dao.NewFavoriteRepository().Delete(ctx, user.ID, pageKey); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func deleteAllFavorites(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	deleted, err := dao.NewFavoriteRepository().DeleteAllFor(ctx, user.ID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true, "deleted": deleted})
}
