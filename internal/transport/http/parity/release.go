package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	agentrelease "github.com/tuxbuddy/manage-service/internal/app/agentrelease"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAgentRelease 暴露 agent 自助升级（self-update）通道的控制面端点：
//
//   - GET  /api/v1/agent-releases/manifest        清单（公开只读：条目自带签名）
//   - GET  /api/v1/agent-releases/artifacts/:name 制品直链（公开只读：agent 侧 sha256 校验）
//   - POST /api/v1/agent-releases/manifest        发布清单（控制台 JWT）
//   - POST /api/v1/agent-releases/artifacts       上传制品（控制台 JWT）
//   - POST /api/v1/agents/:agent_id/self-update-events 事件上报（agent token）
//
// 公开只读面沿用 /repo/ 的先例：内容的信任锚是签名与摘要，不是传输路径。
func RegisterAgentRelease(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/agent-releases/manifest", GetReleaseManifest)
	g.GET("/agent-releases/artifacts/:name", DownloadReleaseArtifact)
	g.POST("/agent-releases/manifest", PublishReleaseManifest)
	g.POST("/agent-releases/artifacts", UploadReleaseArtifact)
	g.POST("/agents/:agent_id/self-update-events", PostSelfUpdateEvents)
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

// PostSelfUpdateEvents 接收 agent 上报的自升级事件（批量，幂等）。
func PostSelfUpdateEvents(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var payload struct {
		Events []agentrelease.EventInput `json:"events"`
	}
	body, err := c.Body()
	if err != nil {
		resp.BadRequest(c, "read body: "+err.Error())
		return
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		resp.BadRequest(c, "body must be JSON: "+err.Error())
		return
	}
	inserted, err := S().AgentRelease.RecordEvents(ctx, agentID, payload.Events)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"received": len(payload.Events), "recorded": inserted})
}
