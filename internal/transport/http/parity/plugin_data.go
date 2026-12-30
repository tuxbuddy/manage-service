package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterPluginData 注册旧插件数据查询/上报接口。
func RegisterPluginData(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/agents/:agent_id/plugin-data", listPluginData)
	g.GET("/agents/:agent_id/plugin-groups", listPluginGroups)
	g.POST("/agents/:agent_id/plugin-data", IngestPluginData)
}

func listPluginData(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	latest := c.Query("latest") == "1" || strings.EqualFold(c.Query("latest"), "true")
	rows, err := S().PluginData.List(ctx, user, agentID,
		c.Query("plugin"), c.Query("group"), c.Query("keyword"), latest, queryInt(c, "limit", 1000))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listPluginGroups(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	groups, err := S().PluginData.Groups(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": groups})
}

// IngestPluginData 由 agent 通过 X-Agent-Token 上报原始压缩 PluginData。
func IngestPluginData(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	body, bodyErr := c.Body()
	if bodyErr != nil {
		resp.BadRequest(c, "read plugin payload failed")
		return
	}
	maxBytes := int64(20 * 1024 * 1024)
	if conf.GlobalConfig != nil && conf.GlobalConfig.PluginData.MaxPayloadBytes > 0 {
		maxBytes = conf.GlobalConfig.PluginData.MaxPayloadBytes
	}
	if int64(len(body)) == 0 {
		resp.BadRequest(c, "empty plugin payload")
		return
	}
	if int64(len(body)) > maxBytes {
		resp.BadRequest(c, "plugin payload too large")
		return
	}
	ids := c.Request.Header.PeekAll("X-Manage-Plugin-Upload")
	if len(ids) > 1 || (len(ids) == 1 && len(ids[0]) == 0) {
		resp.BadRequest(c, "provide a single nonempty plugin upload ID")
		return
	}
	var upload string
	if len(ids) == 1 {
		upload = string(ids[0])
	}
	count, err := S().PluginData.IngestUpload(ctx, agentID, body, upload)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true, "rows": count})
}
