package parity

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/ids"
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
	// 归属项目（issue #75）：可选 project_id 表单字段；服务层校验成员资格。
	projectID := uint64(0)
	if raw := strings.TrimSpace(c.PostForm("project_id")); raw != "" {
		id, perr := ids.ParseProject(raw)
		if perr != nil {
			resp.Fail(ctx, c, perr)
			return
		}
		projectID = id
	}
	artifact, err := S().Artifact.Save(ctx, user, projectID, name, header.Filename,
		header.Header.Get("Content-Type"), file, header.Size)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": artifact})
}

// listArtifacts 物料列表（issue #75 跨部门隔离）：project_id 显式过滤先做
// 项目成员资格校验（非成员 403 no permission for project，与项目级接口同
// 口径）；不传按操作者可见项目集合回落，不再返回全局物料。
func listArtifacts(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := queryProjectID(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, total, page, pageSize, err := S().Artifact.List(ctx, user, projectID,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20), c.Query("keyword"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

func getArtifact(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// 详情与列表同数据范围（issue #75）：跨部门直连读取 403。
	artifact, err := S().Artifact.GetFor(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": artifact})
}

// downloadArtifact 直连下载（issue #75 期望 2）：与列表同数据范围——
// 过滤了列表也挡不住直连下载，跨部门 GET 一律 403。
func downloadArtifact(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifact, err := S().Artifact.GetFor(ctx, user, id)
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
	// 先做数据范围校验（issue #75），再保留「仅创建者或超管可删」的既有约束。
	artifact, err := S().Artifact.GetFor(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if !user.IsSuperAdmin && artifact.CreatedBy != user.ID {
		resp.Fail(ctx, c, forbidden("only creator or super admin can delete artifacts"))
		return
	}
	if err := S().Artifact.Delete(ctx, id); err != nil {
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
		// ProjectID 归属项目（issue #75）：可选；服务层校验成员资格。
		ProjectID uint64 `json:"project_id"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	upload, err := S().Artifact.BeginUpload(ctx, user, req.ProjectID, req.Name, req.Filename,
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
	upload, err := S().Artifact.GetUpload(ctx, user, uploadID)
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
	upload, err := S().Artifact.PutChunk(ctx, user, uploadID, index, body)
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
	artifact, err := S().Artifact.CompleteUpload(ctx, user, uploadID, req.Name)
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
	if err := S().Artifact.AbortUpload(ctx, user, uploadID); err != nil {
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
	artifact, err := S().Artifact.Get(ctx, id)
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
	// 节点侧制品（诊断 profiling 制品 / file_pull 物料）带过期时刻，由保留期
	// 清理器回收（issue #53）；人工上传的运维物料不带过期时刻。
	// 归属项目取节点所属项目（issue #75）：节点侧上传天然落到该部门，
	// 控制台侧按成员资格过滤可见。
	agent, err := S().Agent.Get(ctx, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifact, err := S().Artifact.SaveAgentArtifact(ctx,
		&model.User{Username: "agent-" + strconv.FormatUint(agentID, 10)},
		agent.ProjectID, name, header.Filename, header.Header.Get("Content-Type"), file, header.Size)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": artifact})
}
