package parity

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	repoApp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/pkg/csvx"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

func RegisterRepositoryExtras(h *server.Hertz) {
	g := h.Group("/api/v1")
	RegisterStorageNodeAccess(g)
	g.DELETE("/repositories/:repository_id", deleteRepository)
	g.POST("/projects/:project_id/repositories/batch-apply", batchApplyRepositories)
	g.GET("/projects/:project_id/upstream-profiles", listUpstreamProfiles)
	g.GET("/upstream-profiles/:profile_id", getUpstreamProfile)
	g.POST("/projects/:project_id/upstream-profiles", createUpstreamProfile)
	g.PATCH("/upstream-profiles/:profile_id", updateUpstreamProfile)
	g.DELETE("/upstream-profiles/:profile_id", deleteUpstreamProfile)
	g.PUT("/repositories/:repository_id/filters", setRepositoryFilters)
	g.GET("/projects/:project_id/storage-nodes", listStorageNodes)
	g.POST("/projects/:project_id/storage-nodes", createStorageNode)
	g.PATCH("/storage-nodes/:node_id", updateStorageNode)
	g.DELETE("/storage-nodes/:node_id", deleteStorageNode)
	g.POST("/storage-nodes/:node_id/probe", probeStorageNode)
	g.GET("/storage-nodes/:node_id", getStorageNode)
	// 仓库节点页展开一个节点：仓库分发 / 空间检查 / 最近任务（对齐原版 nodes.vue 的三张子表）。
	g.GET("/projects/:project_id/storage-nodes/:node_id/overview", getStorageNodeOverview)
	g.GET("/repositories/:repository_id/preflight", listPreflight)
	g.POST("/repositories/:repository_id/preflight", createPreflight)
	g.GET("/repositories/:repository_id/enrollments", listEnrollments)
	g.POST("/repositories/:repository_id/enrollments", createEnrollment)
	g.GET("/repositories/:repository_id/install-sources", listInstallSources)
	g.POST("/repositories/:repository_id/install-sources", createInstallSource)
	g.DELETE("/repositories/:repository_id/install-sources/:source_id", deleteInstallSource)
	g.GET("/projects/:project_id/registration-allowlist", listAllowlist)
	g.POST("/projects/:project_id/registration-allowlist", createAllowlist)
	g.DELETE("/projects/:project_id/registration-allowlist/:id", deleteAllowlist)
	g.POST("/repositories/:repository_id/migrate", migrateRepository)
	g.POST("/repositories/:repository_id/sync-async", asyncSyncRepository)
	g.POST("/repositories/:repository_id/publish-async", asyncPublishRepository)
	g.POST("/repositories/:repository_id/sync-remote", syncRepositoryRemote)
	g.POST("/repositories/:repository_id/publish-remote", publishRepositoryRemote)
	g.POST("/repositories/:repository_id/storage-distributions", distributeToStorageNode)
	g.GET("/repositories/:repository_id/storage-distributions", listStorageDistributions)
	g.PATCH("/repositories/:repository_id/sources/:source_id", updateRepositorySource)
	g.DELETE("/repositories/:repository_id/sources/:source_id", deleteRepositorySource)

	g.GET("/repositories/:repository_id/tasks/:task_id", getRepositoryTask)
	g.GET("/repositories/:repository_id/tasks/:task_id/logs/download", downloadTaskLogs)
	g.GET("/repositories/:repository_id/tasks/:task_id/logs", listRepositoryTaskLogs)
	g.GET("/repositories/:repository_id/tasks/:task_id/diagnosis", taskDiagnosis)
	g.POST("/repositories/:repository_id/tasks/:task_id/cancel", cancelRepositoryTask)
	g.POST("/repositories/:repository_id/tasks/:task_id/retry", retryRepositoryTask)

	g.GET("/repositories/:repository_id/sync-schedule", getRepositorySchedule)
	g.PUT("/repositories/:repository_id/sync-schedule", upsertRepositorySchedule)
	g.POST("/repositories/:repository_id/sync-schedule/pause", pauseRepositorySchedule)
	g.POST("/repositories/:repository_id/sync-schedule/resume", resumeRepositorySchedule)

	g.GET("/repositories/:repository_id/gpg-keys", listRepositoryGPGKeys)
	g.GET("/repositories/:repository_id/signing-keys", listRepositorySigningKeys)
	g.GET("/repositories/:repository_id/node-tasks", listRepositoryNodeTasks)
	g.POST("/repositories/:repository_id/gpg-keys", createRepositoryGPGKey)
	g.DELETE("/repositories/:repository_id/gpg-keys/:key_id", deleteRepositoryGPGKey)

	g.GET("/repositories/:repository_id/quarantine", listRepositoryQuarantine)
	g.GET("/repositories/:repository_id/quarantine/history", listRepositoryQuarantineHistory)
	g.POST("/repositories/:repository_id/packages/:package_id/quarantine", quarantinePackage)
	g.POST("/repositories/:repository_id/packages/:package_id/release", releasePackage)
	g.DELETE("/repositories/:repository_id/packages/:package_id", deleteRepositoryPackage)

	g.GET("/repositories/:repository_id/inventory/export", exportRepositoryInventory)
	g.GET("/repositories/:repository_id/validation-report", exportRepositoryValidationReport)
	g.POST("/repositories/:repository_id/inventory/import/preview", previewInventoryImport)
	g.POST("/repositories/:repository_id/inventory/import/confirm", confirmInventoryImport)
	g.POST("/repositories/:repository_id/uploads", beginPackageUpload)
	g.GET("/repositories/:repository_id/uploads/:upload_id", getPackageUpload)
	g.GET("/repositories/:repository_id/uploads/:upload_id/chunks", listPackageUploadChunks)
	g.PUT("/repositories/:repository_id/uploads/:upload_id/chunks/:index", putPackageChunk)
	g.POST("/repositories/:repository_id/uploads/:upload_id/complete", completePackageUpload)
	g.POST("/repositories/:repository_id/uploads/:upload_id/pause", pausePackageUpload)
	g.POST("/repositories/:repository_id/uploads/:upload_id/resume", resumePackageUpload)
	g.DELETE("/repositories/:repository_id/uploads/:upload_id", abortPackageUpload)
	g.GET("/repositories/:repository_id/distributions/export", exportDistributions)
	g.GET("/repositories/:repository_id/distribution-nodes", listDistributionNodes)
	g.GET("/repositories/:repository_id/distributions/:distribution_id", getDistribution)
	g.GET("/repositories/:repository_id/node-artifacts", listNodeArtifacts)
	g.POST("/repositories/:repository_id/node-artifacts", uploadNodeArtifact)
	g.GET("/repositories/:repository_id/node-artifacts/:artifact_id/download", downloadNodeArtifact)
	g.DELETE("/repositories/:repository_id/node-artifacts/:artifact_id", deleteNodeArtifact)
	g.POST("/repositories/:repository_id/package-install", installRepositoryPackages)
	g.POST("/repositories/:repository_id/package-install/preview", previewPackageInstall)
	g.POST("/repositories/:repository_id/packages/:package_id/delete-preview", previewPackageDelete)
	g.POST("/repositories/:repository_id/revisions/gc", gcRevisions)
	g.POST("/repositories/:repository_id/ai-analysis", RepositoryAIAnalysis)
	g.GET("/repositories/:repository_id/ai-context", RepositoryAIContext)
	g.GET("/repositories/:repository_id/ai-analyses", listRepositoryAnalyses)
	g.GET("/repositories/:repository_id/ai-analyses/:analysis_id", getRepositoryAnalysis)
	g.POST("/ai-analyses/:analysis_id/feedback", feedbackRepositoryAnalysis)
}

func deleteRepository(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().Delete(ctx, user, repositoryID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

type sourceUpdateReq struct {
	Name          *string `json:"name"`
	URL           *string `json:"url"`
	PackageFormat *string `json:"package_format"`
	Arch          *string `json:"arch"`
	Description   *string `json:"description"`
	Enabled       *bool   `json:"enabled"`
}

func updateRepositorySource(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	sourceID, err := pathID(c, "source_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req sourceUpdateReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := repoApp.Default().UpdateSource(ctx, user, repositoryID, sourceID, repoApp.SourceUpdate{
		Name: req.Name, URL: req.URL, PackageFormat: req.PackageFormat, Arch: req.Arch,
		Description: req.Description, Enabled: req.Enabled,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"source": view})
}

func deleteRepositorySource(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	sourceID, err := pathID(c, "source_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().DeleteSource(ctx, user, repositoryID, sourceID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func getRepositoryTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	detail, err := repoApp.Default().GetTaskDetail(ctx, user, repositoryID, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, detail)
}

func cancelRepositoryTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := repoApp.Default().CancelTask(ctx, user, repositoryID, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func retryRepositoryTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := repoApp.Default().RetryTask(ctx, user, repositoryID, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func getRepositorySchedule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := repoApp.Default().GetSchedule(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"schedule": view})
}

func upsertRepositorySchedule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		IntervalSec int  `json:"interval_sec"`
		Enabled     bool `json:"enabled"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := repoApp.Default().UpsertSchedule(ctx, user, repositoryID, req.IntervalSec, req.Enabled)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"schedule": view})
}

func pauseRepositorySchedule(ctx context.Context, c *app.RequestContext) {
	setRepositoryScheduleEnabled(ctx, c, false)
}

func resumeRepositorySchedule(ctx context.Context, c *app.RequestContext) {
	setRepositoryScheduleEnabled(ctx, c, true)
}

func setRepositoryScheduleEnabled(ctx context.Context, c *app.RequestContext, enabled bool) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := repoApp.Default().SetScheduleEnabled(ctx, user, repositoryID, enabled)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"schedule": view})
}

func listRepositoryGPGKeys(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListGPGKeys(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listRepositorySigningKeys(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().SigningKeys(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listRepositoryNodeTasks(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListNodeTasks(ctx, user, repositoryID, queryInt(c, "limit", 100))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createRepositoryGPGKey(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Name      string `json:"name"`
		PublicKey string `json:"public_key"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := repoApp.Default().RegisterGPGKey(ctx, user, repositoryID, req.Name, req.PublicKey)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"key": view})
}

func deleteRepositoryGPGKey(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	keyID, err := pathID(c, "key_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().DeleteGPGKey(ctx, user, repositoryID, keyID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func listRepositoryQuarantine(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListQuarantine(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func quarantinePackage(ctx context.Context, c *app.RequestContext) {
	setPackageQuarantine(ctx, c, true)
}

func releasePackage(ctx context.Context, c *app.RequestContext) {
	setPackageQuarantine(ctx, c, false)
}

func setPackageQuarantine(ctx context.Context, c *app.RequestContext, quarantined bool) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	packageID, err := pathID(c, "package_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	_ = bindJSON(c, &req)
	if err := repoApp.Default().SetQuarantine(ctx, user, repositoryID, packageID, quarantined, req.Reason); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func deleteRepositoryPackage(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	packageID, err := pathID(c, "package_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := repoApp.Default().DeletePackage(ctx, user, repositoryID, packageID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task})
}

func exportRepositoryInventory(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ExportInventory(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if c.Query("format") != "csv" {
		resp.Success(c, map[string]any{"list": rows})
		return
	}
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	_ = writer.Write(csvx.Row("name", "version", "release", "epoch", "arch", "location", "size",
		"checksum_type", "checksum", "summary", "quarantined"))
	for _, row := range rows {
		_ = writer.Write(csvx.Row(row.Name, row.Version, row.Release, row.Epoch, row.Arch,
			row.Location, strconv.FormatInt(row.Size, 10), row.ChecksumType, row.Checksum,
			row.Summary, strconv.FormatBool(row.Quarantined)))
	}
	writer.Flush()
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=repository-%d-packages.csv", repositoryID))
	c.SetContentType("text/csv; charset=utf-8")
	c.SetBodyString(buf.String())
}

func installRepositoryPackages(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	repoView, err := repoApp.Default().Get(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		AgentIDs []uint64 `json:"agent_ids"`
		Packages []string `json:"packages"`
		Action   string   `json:"action"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	payload, _ := json.Marshal(map[string]any{"packages": req.Packages, "action": req.Action})
	task, err := S().Ops.Create(ctx, user, repoView.ProjectID, "package_install",
		req.AgentIDs, payload)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task})
}

// ---- 仓库包分片上传 ----

func beginPackageUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Filename  string `json:"filename"`
		Name      string `json:"name"`
		Version   string `json:"version"`
		Release   string `json:"release"`
		Arch      string `json:"arch"`
		Size      int64  `json:"size"`
		ChunkSize int64  `json:"chunk_size"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	upload, err := repoApp.Default().BeginPackageUpload(ctx, user, repositoryID, repoApp.PackageUploadInput{
		Filename: req.Filename, Name: req.Name, Version: req.Version, Release: req.Release,
		Arch: req.Arch, Size: req.Size, ChunkSize: req.ChunkSize,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"upload": upload})
}

func getPackageUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	upload, err := repoApp.Default().GetPackageUpload(ctx, user, repositoryID, uploadID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"upload": upload})
}

func putPackageChunk(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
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
	upload, err := repoApp.Default().PutPackageChunk(ctx, user, repositoryID, uploadID, index, body)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"upload": upload})
}

func completePackageUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	pkg, err := repoApp.Default().CompletePackageUpload(ctx, user, repositoryID, uploadID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"package": pkg})
}

func abortPackageUpload(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().AbortPackageUpload(ctx, user, repositoryID, uploadID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func previewInventoryImport(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Rows []repoApp.InventoryRow `json:"rows"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	preview, err := repoApp.Default().PreviewInventoryImport(ctx, user, repositoryID, req.Rows)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, preview)
}

func confirmInventoryImport(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Rows []repoApp.InventoryRow `json:"rows"`
		Mode string                 `json:"mode"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	updated, missing, err := repoApp.Default().ConfirmInventoryImport(ctx, user, repositoryID, req.Rows, req.Mode)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"updated": updated, "missing": missing})
}

// ---- 存储节点 / 预检 / 节点注册 / 安装源 / allowlist / 迁移 ----

func listStorageNodes(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListStorageNodes(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req repoApp.StorageNodeInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	node, err := repoApp.Default().CreateStorageNode(ctx, user, projectID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": node, "token": node.Secret})
}

func updateStorageNode(ctx context.Context, c *app.RequestContext) {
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
		Name     *string `json:"name"`
		BaseURL  *string `json:"base_url"`
		RootPath *string `json:"root_path"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	node, err := repoApp.Default().UpdateStorageNode(ctx, user, nodeID, req.Name, req.BaseURL, req.RootPath)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": node})
}

func deleteStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	nodeID, err := pathID(c, "node_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().DeleteStorageNode(ctx, user, nodeID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func probeStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	nodeID, err := pathID(c, "node_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	node, err := repoApp.Default().ProbeStorageNode(ctx, user, nodeID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": node})
}

func getStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	nodeID, err := pathID(c, "node_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	node, err := repoApp.Default().GetStorageNode(ctx, user, nodeID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": node})
}

func listPreflight(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListPreflight(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createPreflight(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID uint64 `json:"node_id"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	record, err := repoApp.Default().Preflight(ctx, user, repositoryID, req.NodeID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"record": record})
}

func listEnrollments(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListEnrollments(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createEnrollment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID   uint64 `json:"node_id"`
		TTLHours int    `json:"ttl_hours"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	token, row, err := repoApp.Default().CreateEnrollment(ctx, user, repositoryID, req.NodeID, req.TTLHours)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"enrollment": row, "token_value": token})
}

func listInstallSources(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListInstallSources(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createInstallSource(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().CreateInstallSource(ctx, user, repositoryID, req.Name, req.URL)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"source": row})
}

func deleteInstallSource(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	sourceID, err := pathID(c, "source_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().DeleteInstallSource(ctx, user, repositoryID, sourceID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func listAllowlist(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListAllowlist(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createAllowlist(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Pattern string `json:"pattern"`
		Note    string `json:"note"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().CreateAllowlist(ctx, user, projectID, req.Pattern, req.Note)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"allowlist": row})
}

func deleteAllowlist(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().DeleteAllowlist(ctx, user, projectID, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func migrateRepository(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID uint64 `json:"node_id"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := repoApp.Default().MigrateRepository(ctx, user, repositoryID, req.NodeID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task})
}

func syncRepositoryRemote(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID uint64 `json:"node_id"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := repoApp.Default().SyncRemote(ctx, user, repositoryID, req.NodeID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task})
}

func publishRepositoryRemote(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID uint64 `json:"node_id"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := repoApp.Default().PublishRemote(ctx, user, repositoryID, req.NodeID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task})
}

func asyncSyncRepository(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().TriggerSyncAsync(ctx, user, repositoryID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"queued": true})
}

func asyncPublishRepository(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().PublishAsync(ctx, user, repositoryID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"queued": true})
}

func listUpstreamProfiles(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListUpstreamProfiles(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createUpstreamProfile(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req repoApp.ProfileInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().CreateUpstreamProfile(ctx, user, projectID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"profile": row})
}

func getUpstreamProfile(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	profileID, err := pathID(c, "profile_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().GetUpstreamProfile(ctx, user, profileID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"profile": row})
}

func updateUpstreamProfile(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	profileID, err := pathID(c, "profile_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req repoApp.ProfileInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().UpdateUpstreamProfile(ctx, user, profileID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"profile": row})
}

func deleteUpstreamProfile(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	profileID, err := pathID(c, "profile_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().DeleteUpstreamProfile(ctx, user, profileID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func setRepositoryFilters(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Include []string `json:"include_packages"`
		Exclude []string `json:"exclude_packages"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().SetPackageFilters(ctx, user, repositoryID, req.Include, req.Exclude); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func batchApplyRepositories(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Items []repoApp.BatchApplyItem `json:"items"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, failures, err := repoApp.Default().BatchApply(ctx, user, projectID, req.Items)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": views, "failures": failures})
}

func previewPackageDelete(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	packageID, err := pathID(c, "package_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	pkg, err := repoApp.Default().PreviewPackageDelete(ctx, user, repositoryID, packageID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"package": pkg})
}

func previewPackageInstall(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		AgentIDs []uint64 `json:"agent_ids"`
		Packages []string `json:"packages"`
		Action   string   `json:"action"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	preview, err := repoApp.Default().PreviewPackageInstall(ctx, user, repositoryID,
		req.AgentIDs, req.Packages, req.Action)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, preview)
}

func listRepositoryTaskLogs(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().TaskLogs(ctx, user, repositoryID, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listPackageUploadChunks(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	uploadID, err := pathID(c, "upload_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	upload, chunks, err := repoApp.Default().PackageUploadChunks(ctx, user, repositoryID, uploadID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"upload": upload, "list": chunks})
}

func listRepositoryQuarantineHistory(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().QuarantineHistory(ctx, user, repositoryID, queryInt(c, "limit", 200))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func exportRepositoryValidationReport(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ValidationReport(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if c.Query("format") != "csv" {
		resp.Success(c, map[string]any{"list": rows, "issues": len(rows)})
		return
	}
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	_ = writer.Write(csvx.Row("package_id", "name", "version", "release", "arch", "quarantined", "issues"))
	for _, row := range rows {
		_ = writer.Write(csvx.Row(strconv.FormatUint(row.PackageID, 10), row.Name, row.Version,
			row.Release, row.Arch, strconv.FormatBool(row.Quarantined), row.Issues))
	}
	writer.Flush()
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=repository-%d-validation.csv", repositoryID))
	c.SetContentType("text/csv; charset=utf-8")
	c.SetBodyString(buf.String())
}

func downloadTaskLogs(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	text, err := repoApp.Default().TaskLogsText(ctx, user, repositoryID, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=task-%d.log", taskID))
	c.SetContentType("text/plain; charset=utf-8")
	c.SetBodyString(text)
}

func taskDiagnosis(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	detail, err := repoApp.Default().TaskDiagnosis(ctx, user, repositoryID, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if c.Query("download") == "1" {
		raw, _ := json.MarshalIndent(detail, "", "  ")
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="repository-task-%d-diagnosis.json"`, taskID))
		c.Data(200, "application/json", raw)
		return
	}
	resp.Success(c, detail)
}

func gcRevisions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Keep int `json:"keep"`
	}
	_ = bindJSON(c, &req)
	removed, err := repoApp.Default().GCRevisions(ctx, user, repositoryID, req.Keep)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"removed": removed})
}

func distributeToStorageNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID   uint64 `json:"node_id"`
		Revision string `json:"revision"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().DistributeToNode(ctx, user, repositoryID, req.NodeID, req.Revision)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"distribution": row})
}

func listStorageDistributions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListStorageDistributions(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func setPackageUploadPaused(paused bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		user, ok := requireUser(ctx, c)
		if !ok {
			return
		}
		repositoryID, err := pathID(c, "repository_id")
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		uploadID, err := pathID(c, "upload_id")
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		upload, err := repoApp.Default().SetPackageUploadPaused(ctx, user, repositoryID, uploadID, paused)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, map[string]any{"upload": upload})
	}
}

func pausePackageUpload(ctx context.Context, c *app.RequestContext) {
	setPackageUploadPaused(true)(ctx, c)
}

func resumePackageUpload(ctx context.Context, c *app.RequestContext) {
	setPackageUploadPaused(false)(ctx, c)
}

func getDistribution(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	distributionID, err := pathID(c, "distribution_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().GetDistribution(ctx, user, repositoryID, distributionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"distribution": row})
}

func listDistributionNodes(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().DistributionNodes(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func exportDistributions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ExportDistributions(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var buffer bytes.Buffer
	writer := csv.NewWriter(&buffer)
	_ = writer.Write(csvx.Row("id", "repository_id", "revision_id", "agent_id", "status", "message",
		"created_at", "updated_at"))
	for _, row := range rows {
		_ = writer.Write(csvx.Row(
			strconv.FormatUint(row.ID, 10), strconv.FormatUint(row.RepositoryID, 10),
			strconv.FormatUint(row.RevisionID, 10), strconv.FormatUint(row.AgentID, 10),
			row.Status, row.Message, row.CreatedAt.Format("2006-01-02 15:04:05"),
			row.UpdatedAt.Format("2006-01-02 15:04:05"),
		))
	}
	writer.Flush()
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="repository-%d-distributions.csv"`, repositoryID))
	c.Data(200, "text/csv; charset=utf-8", buffer.Bytes())
}

func listNodeArtifacts(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := repoApp.Default().ListNodeArtifacts(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func uploadNodeArtifact(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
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
	nodeID, _ := strconv.ParseUint(strings.TrimSpace(c.PostForm("node_id")), 10, 64)
	row, err := repoApp.Default().RegisterNodeArtifact(ctx, user, repositoryID, nodeID,
		c.PostForm("name"), c.PostForm("version"), c.PostForm("arch"), header.Filename,
		header.Size, file)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"artifact": row})
}

func downloadNodeArtifact(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifactID, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoApp.Default().GetNodeArtifact(ctx, user, repositoryID, artifactID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", row.Filename))
	// ServeFileUncompressed：c.File 会按 Accept-Encoding 把已压缩的 RPM/附件再 gzip 一份写到同目录（<file>.hertzgzip），浪费 CPU 且发布目录膨胀。
	app.ServeFileUncompressed(c, row.StoragePath)
}

func deleteNodeArtifact(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	artifactID, err := pathID(c, "artifact_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().DeleteNodeArtifact(ctx, user, repositoryID, artifactID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func getStorageNodeOverview(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	nodeID, err := pathID(c, "node_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	overview, err := repoApp.Default().NodeOverview(ctx, user, projectID, nodeID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, overview)
}
