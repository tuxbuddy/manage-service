package parity

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAgentRelease 暴露 agent 自助升级（self-update）通道的控制面端点：
//
//   - GET  /api/v1/agent-releases/artifacts/:name 制品直链（公开只读：agent 侧 sha256 校验）
//   - POST /api/v1/agent-releases/manifest        发布清单（控制台 JWT）
//   - POST /api/v1/agent-releases/artifacts       上传制品（控制台 JWT）
//
// 清单 GET 与事件上报不在此注册：清单读取走 selfupdate.serveReleaseManifest
// （控制面已发布清单优先、流水线转发兜底），事件上报走 selfupdate 的入账面——
// 同一路径只允许一个注册者（Hertz 路由冲突即启动失败）。
// 公开只读面沿用 /repo/ 的先例：内容的信任锚是签名与摘要，不是传输路径。
func RegisterAgentRelease(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/agent-releases/artifacts/:name", DownloadReleaseArtifact)
	g.POST("/agent-releases/manifest", PublishReleaseManifest)
	g.POST("/agent-releases/artifacts", UploadReleaseArtifact)
}

// GetReleaseManifest 按 channel 返回已发布清单；缺省 stable。
func GetReleaseManifest(ctx context.Context, c *app.RequestContext) {
	raw, err := S().AgentRelease.GetManifest(c.Query("channel"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.SetContentType("application/json; charset=utf-8")
	c.SetBodyStream(bytes.NewReader(raw), len(raw))
}

// DownloadReleaseArtifact 按文件名流式返回升级制品。
//
// 用仓内既有的 ServeFileUncompressed 发送（与运维物料下载同款）：
// handler 不持有文件句柄，响应体由传输层在 handler 返回后消费。
func DownloadReleaseArtifact(ctx context.Context, c *app.RequestContext) {
	path, err := S().AgentRelease.ArtifactPath(c.Param("name"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", c.Param("name")))
	app.ServeFileUncompressed(c, path)
}

// PublishReleaseManifest 校验并发布一份清单（覆盖该 channel）。
func PublishReleaseManifest(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	body, err := c.Body()
	if err != nil {
		resp.BadRequest(c, "read body: "+err.Error())
		return
	}
	channel, releases, err := S().AgentRelease.PublishManifest(body)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"channel": channel, "releases": releases})
}

// UploadReleaseArtifact 保存一个升级制品（?name=<文件名>，请求体为文件字节）。
func UploadReleaseArtifact(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		resp.BadRequest(c, "name is required")
		return
	}
	body, err := c.Body()
	if err != nil {
		resp.BadRequest(c, "read body: "+err.Error())
		return
	}
	declared := int64(c.Request.Header.ContentLength())
	if err := S().AgentRelease.PutArtifact(name, declared, bytes.NewReader(body)); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"name": name, "size": len(body)})
}
