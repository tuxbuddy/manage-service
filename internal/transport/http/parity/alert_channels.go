// alert_channels.go 告警中心补充面：通知渠道 CRUD / 测试 与 规则模板列表。
//
// 通知渠道为全局配置（仅超级管理员可读写，密钥脱敏输出）；规则模板为静态目录，
// 任意登录用户可读（前端「从模板创建」用）。
package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAlertCenter 注册告警中心补充路由（渠道管理 + 规则模板）。
func RegisterAlertCenter(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/alert-rule-presets", listAlertRulePresets)
	g.GET("/alert-channels", listAlertChannels)
	g.POST("/alert-channels", createAlertChannel)
	g.PUT("/alert-channels/:channel_id", updateAlertChannel)
	g.DELETE("/alert-channels/:channel_id", deleteAlertChannel)
	g.POST("/alert-channels/:channel_id/test", testAlertChannel)
}

func listAlertRulePresets(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	resp.Success(c, map[string]any{"list": alertapp.RulePresets()})
}

func listAlertChannels(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	views, err := S().Alert.ListChannels(ctx, user)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": views})
}

func createAlertChannel(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req alertapp.ChannelInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Alert.CreateChannel(ctx, user, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"channel": view})
}

func updateAlertChannel(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	channelID, err := pathID(c, "channel_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req alertapp.ChannelInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Alert.UpdateChannel(ctx, user, channelID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"channel": view})
}

func deleteAlertChannel(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	channelID, err := pathID(c, "channel_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Alert.DeleteChannel(ctx, user, channelID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func testAlertChannel(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	channelID, err := pathID(c, "channel_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Alert.TestChannel(ctx, user, channelID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}
