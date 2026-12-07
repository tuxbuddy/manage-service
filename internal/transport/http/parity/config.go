package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterConfig 暴露少量只读运行配置，对应旧 GetRunMode。
func RegisterConfig(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/config/run-mode", runMode)
}

func runMode(ctx context.Context, c *app.RequestContext) {
	mode := "debug"
	if conf.GlobalConfig != nil && conf.GlobalConfig.Server.Mode != "" {
		mode = conf.GlobalConfig.Server.Mode
	}
	resp.Success(c, map[string]any{"mode": mode})
}
