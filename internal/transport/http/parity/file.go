// file.go 主机文件管理（只读）REST 面：
//
//   - 浏览器（控制台 JWT，路径不带 /agents/ 前缀避免误判为 agent 端点）：
//     POST /api/v1/files/requests、GET /api/v1/files/requests/:request_id、
//     GET  /api/v1/files/requests/:request_id/content
//   - agent（X-Agent-Token；注册在主监听器与 agent 监听器两面）：
//     GET  /api/v1/agents/:agent_id/file-work
//     POST /api/v1/agents/:agent_id/file-result
package parity

import (
	"context"
	"fmt"
	"io"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	fileapp "github.com/tuxbuddy/manage-service/internal/app/filemanager"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RegisterFile 注册浏览器侧文件管理路由（主监听器）。
func RegisterFile(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/files/requests", createFileRequest)
	g.GET("/files/requests/:request_id", getFileRequest)
	g.GET("/files/requests/:request_id/content", downloadFileRequestContent)
}

// RegisterFileAgentMain 在主监听器上挂 agent 侧文件管理路由
// （agent 可能只连主监听器，与 terminal 同构）。
func RegisterFileAgentMain(h *server.Hertz) {
	h.GET("/api/v1/agents/:agent_id/file-work", pullAgentFileWork)
	h.POST("/api/v1/agents/:agent_id/file-result", reportAgentFileResult)
}

// RegisterFileAgentRoutes 注册 agent 侧文件管理路由（agent 专用监听器）。
func RegisterFileAgentRoutes(ah *server.Hertz) {
	ah.GET("/api/v1/agents/:agent_id/file-work", pullAgentFileWork)
	ah.POST("/api/v1/agents/:agent_id/file-result", reportAgentFileResult)
}

func createFileRequest(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req fileapp.CreateInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := fileapp.Default().CreateRequest(ctx, user, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"request": view})
}

func getFileRequest(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	requestID, err := pathID(c, "request_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	out, err := fileapp.Default().GetRequest(ctx, user, requestID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, out)
}

// chunkReader 顺序读取已落库的下载分块（避免把全部分块再拼成一份大缓冲）。
type chunkReader struct {
	chunks []*model.FileChunk
	idx    int
	off    int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	for {
		if r.idx >= len(r.chunks) {
			return 0, io.EOF
		}
		cur := r.chunks[r.idx].Data
		if r.off >= len(cur) {
			r.idx++
			r.off = 0
			continue
		}
		n := copy(p, cur[r.off:])
		r.off += n
		return n, nil
	}
}

func downloadFileRequestContent(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	requestID, err := pathID(c, "request_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	filename, chunks, totalSize, err := fileapp.Default().Content(ctx, user, requestID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.SetContentType("application/octet-stream")
	c.SetBodyStream(&chunkReader{chunks: chunks}, int(totalSize))
}

// ---- agent 面 handler ----

func pullAgentFileWork(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	work, err := fileapp.Default().AgentWork(ctx, agentID, queryInt(c, "limit", 10))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, work)
}

func reportAgentFileResult(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req fileapp.AgentResult
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := fileapp.Default().AgentResult(ctx, agentID, req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}
