package parity

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	artifactsvc "github.com/tuxbuddy/manage-service/internal/app/artifact"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func RegisterArtifact(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/artifacts", uploadArtifact)
	g.GET("/artifacts", listArtifacts)
	g.GET("/artifacts/:artifact_id", getArtifact)
	g.GET("/artifacts/:artifact_id/download", downloadArtifact)
	g.DELETE("/artifacts/:artifact_id", deleteArtifact)

	g.POST("/artifacts/uploads", beginArtifactUpload)
	g.GET("/artifacts/uploads/:upload_id", getArtifactUpload)
	g.PUT("/artifacts/uploads/:upload_id/chunks/:index", putArtifactChunk)
	g.POST("/artifacts/uploads/:upload_id/complete", completeArtifactUpload)
	g.DELETE("/artifacts/uploads/:upload_id", abortArtifactUpload)

	g.GET("/agents/:agent_id/artifacts/:artifact_id/download", agentDownloadArtifact)
	g.POST("/agents/:agent_id/artifacts", UploadAgentArtifact)
}

func uploadArtifact(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	header, err := c.FormFile("file")
	if err != nil {
		resp.BadRequest(c, "file is required")
		return
	}
	file, err := header.Open()
	if err != nil {
		resp.BadRequest(c, "open uploaded file failed")
		return
	}
	defer file.Close()
	name := strings.TrimSpace(c.PostForm("name"))
	artifact, err := artifactsvc.NewService().Save(ctx, user, name, header.Filename,
		header.Header.Get("Content-Type"), file, header.Size)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": artifact})
}

func listArtifacts(ctx context.Context, c *app.RequestContext) {
	rows, total, page, pageSize, err := artifactsvc.NewService().List(ctx,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20), c.Query("keyword"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

func getArtifact(ctx context.Context, c *app.RequestContext) {
	id, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifact, err := artifactsvc.NewService().Get(ctx, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": artifact})
}

func downloadArtifact(ctx context.Context, c *app.RequestContext) {
	id, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifact, err := artifactsvc.NewService().Get(ctx, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", artifact.Filename))
	// ServeFileUncompressed：c.File 会按 Accept-Encoding 把已压缩的 RPM/附件再 gzip 一份写到同目录（<file>.hertzgzip），浪费 CPU 且发布目录膨胀。
	app.ServeFileUncompressed(c, artifact.StoragePath)
}

func deleteArtifact(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifact, err := artifactsvc.NewService().Get(ctx, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if !user.IsSuperAdmin && artifact.CreatedBy != user.ID {
		resp.Fail(ctx, c, forbidden("only creator or super admin can delete artifacts"))
		return
	}
	if err := artifactsvc.NewService().Delete(ctx, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func beginArtifactUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		Name      string `json:"name"`
		Filename  string `json:"filename"`
		Size      int64  `json:"size"`
		ChunkSize int64  `json:"chunk_size"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	upload, err := artifactsvc.NewService().BeginUpload(ctx, user, req.Name, req.Filename,
		req.Size, req.ChunkSize)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"upload": upload})
}

func getArtifactUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	upload, err := artifactsvc.NewService().GetUpload(ctx, user, uploadID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"upload": upload})
}

func putArtifactChunk(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	index, err := pathInt(c, "index")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	body, err := c.Body()
	if err != nil {
		resp.BadRequest(c, "read chunk failed")
		return
	}
	upload, err := artifactsvc.NewService().PutChunk(ctx, user, uploadID, index, body)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"upload": upload})
}

func completeArtifactUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	_ = bindJSON(c, &req)
	artifact, err := artifactsvc.NewService().CompleteUpload(ctx, user, uploadID, req.Name)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": artifact})
}

func abortArtifactUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := artifactsvc.NewService().AbortUpload(ctx, user, uploadID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func agentDownloadArtifact(ctx context.Context, c *app.RequestContext) {
	id, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifact, err := artifactsvc.NewService().Get(ctx, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", artifact.Filename))
	// ServeFileUncompressed：c.File 会按 Accept-Encoding 把已压缩的 RPM/附件再 gzip 一份写到同目录（<file>.hertzgzip），浪费 CPU 且发布目录膨胀。
	app.ServeFileUncompressed(c, artifact.StoragePath)
}

// AgentDownloadArtifact 是 agent 专用监听器使用的导出入口。
func AgentDownloadArtifact(ctx context.Context, c *app.RequestContext) { agentDownloadArtifact(ctx, c) }

// UploadAgentArtifact 由 agent 上传本地文件到物料 CAS（file_pull 动作）。
func UploadAgentArtifact(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	header, err := c.FormFile("file")
	if err != nil {
		resp.BadRequest(c, "file is required")
		return
	}
	file, err := header.Open()
	if err != nil {
		resp.BadRequest(c, "open uploaded file failed")
		return
	}
	defer file.Close()
	name := strings.TrimSpace(c.PostForm("name"))
	artifact, err := artifactsvc.NewService().Save(ctx,
		&model.User{Username: "agent-" + strconv.FormatUint(agentID, 10)},
		name, header.Filename, header.Header.Get("Content-Type"), file, header.Size)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": artifact})
}
