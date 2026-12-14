// resources.go 统一资源解析入口（issue #6 Resource Contract）：以稳定
// resource_id 查询资源对象（项目可见性内），替代「IP 即主标识」的旧约定。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterResources 注册资源解析与 Provider 列举面（issue #6 / #7）。
func RegisterResources(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/resources", listResources)
	g.GET("/resource-providers", listResourceProviders)
	g.GET("/resources/:resource_id", getResource)
}

// listResources 跨 Provider 统一资源列表（?kind=&source=&page=&page_size=，
// 操作者项目可见性内；source = Provider 注册键）。
func listResources(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	rows, total, page, pageSize, err := S().Resource.ListResources(ctx, user,
		queryInt(c, "page", 1), queryInt(c, "page_size", 50),
		strings.TrimSpace(c.Query("kind")), strings.TrimSpace(c.Query("source")))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

// listResourceProviders Provider 目录（注册表快照：名字 / 来源 / kinds /
// 能力声明 read_only·risk_level·approval_required——三项取自 Provider 自己的
// Capability 声明，注册期已校验，控制面不猜默认值）。
func listResourceProviders(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	resp.Success(c, map[string]any{"list": S().Resource.Providers()})
}

func getResource(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	resource, err := S().Resource.Resolve(ctx, user, c.Param("resource_id"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"resource": resource})
}
