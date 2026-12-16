// relay.go 中继节点配置的 REST 入口（r31）：
//
//   - 节点配置面：项目内列表 / 创建 / 详情 / 更新 / 删除（项目管理员）；
//   - 下发面：apply 把配置渲染成 relay 插件清单，经 plugin_action configure
//     下发到绑定 agent；yaml 返回与 apply 完全一致的下发内容供页面预览。
package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	relayapp "github.com/tuxbuddy/manage-service/internal/app/relay"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterRelay 注册中继节点配置路由。
func RegisterRelay(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/relay/nodes", listRelayNodes)
	g.POST("/projects/:project_id/relay/nodes", createRelayNode)
	g.GET("/relay/nodes/:id", getRelayNode)
	g.PUT("/relay/nodes/:id", updateRelayNode)
	g.DELETE("/relay/nodes/:id", deleteRelayNode)
	g.POST("/relay/nodes/:id/apply", applyRelayNode)
	g.GET("/relay/nodes/:id/yaml", relayNodeYAML)
}

func listRelayNodes(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, err := S().Relay.List(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": views})
}

func createRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req relayapp.NodeInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.Create(ctx, user, projectID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": view})
}

func getRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.Get(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": view})
}

func updateRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req relayapp.NodeInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.Update(ctx, user, id, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": view})
}

func deleteRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Relay.Delete(ctx, user, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func applyRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := S().Relay.Apply(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, viewErr := S().Relay.Get(ctx, user, id)
	if viewErr != nil {
		view = nil
	}
	resp.Success(c, map[string]any{"task": task, "node": view})
}

func relayNodeYAML(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	content, err := S().Relay.YAML(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"yaml": content})
}
