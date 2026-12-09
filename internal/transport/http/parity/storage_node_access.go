package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/route"

	repoApp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterStorageNodeAccess 注册仓库节点的手动注册 / 安装 / 升级接口。
// 传入 /api/v1 分组（与 storage-nodes 其它路由同组）。
func RegisterStorageNodeAccess(g *route.RouterGroup) {
	g.POST("/storage-nodes/:node_id/register", registerStorageNode)
	g.POST("/storage-nodes/:node_id/install", installStorageNode)
	g.POST("/storage-nodes/:node_id/upgrade", upgradeStorageNode)
}

// nodeBaseURL 用入站请求的 Host 还原控制面地址（前端经 nginx 反代，X-Forwarded-Proto 为准）。
func nodeBaseURL(c *app.RequestContext) string {
	scheme := strings.ToLower(strings.TrimSpace(string(c.Request.Header.Peek("X-Forwarded-Proto"))))
	if scheme != "https" {
		scheme = "http"
	}
	host := strings.TrimSpace(string(c.Host()))
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

func registerStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	nodeID, err := pathID(c, "node_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Rotate *bool `json:"rotate"`
	}
	_ = bindJSON(c, &req)
	rotate := true
	if req.Rotate != nil {
		rotate = *req.Rotate
	}
	svc := repoApp.Default()
	base := nodeBaseURL(c)
	var access *repoApp.StorageNodeAccess
	if rotate {
		node, token, err := svc.RotateStorageNodeSecret(ctx, user, nodeID)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		access = repoApp.BuildStorageNodeAccess(node, base, token)
		resp.Success(c, map[string]any{"node": node, "access": access, "rotated": true})
		return
	}
	_, access, err = svc.StorageNodeAccess(ctx, user, nodeID, base)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"access": access, "rotated": false})
}

func installStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	nodeID, err := pathID(c, "node_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	_, access, err := repoApp.Default().StorageNodeAccess(ctx, user, nodeID, nodeBaseURL(c))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"access": access})
}

func upgradeStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	nodeID, err := pathID(c, "node_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	_, access, err := repoApp.Default().StorageNodeAccess(ctx, user, nodeID, nodeBaseURL(c))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"access": access})
}
