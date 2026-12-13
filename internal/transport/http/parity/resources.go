// resources.go 统一资源解析入口（issue #6 Resource Contract）：以稳定
// resource_id 查询资源对象（项目可见性内），替代「IP 即主标识」的旧约定。
package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterResources 注册资源解析面。
func RegisterResources(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/resources/:resource_id", getResource)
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
