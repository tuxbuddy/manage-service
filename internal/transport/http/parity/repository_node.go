package parity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	repoApp "github.com/tuxbuddy/manage-service/internal/app/repository"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

const nodeTokenHeader = "X-Repository-Node-Token"

// RegisterRepositoryNode 注册远程 repository-node worker 的接入端点。
// 这些端点不走 JWT/agent token，由 handler 校验节点专属 token。
func RegisterRepositoryNode(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/repository-node/heartbeat", nodeHeartbeat)
	g.POST("/repository-node/enroll", nodeEnroll)
	g.POST("/repository-node/tasks/claim", nodeClaimTasks)
	g.POST("/repository-node/tasks/:task_id/heartbeat", nodeTaskHeartbeat)
	g.POST("/repository-node/tasks/:task_id/commit", nodeCommitTask)
	g.GET("/repository-node/files", nodeRepositoryFile)
}

func authenticateNode(ctx context.Context, c *app.RequestContext, nodeID uint64) error {
	if nodeID == 0 {
		return apperrors.BadRequest("node_id is required")
	}
	node, err := repoApp.Default().GetStorageNodeForWorker(ctx, nodeID)
	if err != nil {
		return apperrors.NotFound("storage node not found")
	}
	token := strings.TrimSpace(string(c.GetHeader(nodeTokenHeader)))
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(node.Secret)) != 1 {
		return apperrors.Unauthorized("invalid repository node token")
	}
	return nil
}

func nodeEnroll(ctx context.Context, c *app.RequestContext) {
	var req struct {
		Token   string `json:"token"`
		Version string `json:"version"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := repoApp.Default().ExchangeEnrollment(ctx, req.Token, req.Version)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, result)
}

func nodeHeartbeat(ctx context.Context, c *app.RequestContext) {
	var req struct {
		NodeID  uint64 `json:"node_id"`
		Version string `json:"version"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := authenticateNode(ctx, c, req.NodeID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().HeartbeatNode(ctx, req.NodeID, req.Version); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func nodeClaimTasks(ctx context.Context, c *app.RequestContext) {
	var req struct {
		NodeID uint64 `json:"node_id"`
		Limit  int    `json:"limit"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := authenticateNode(ctx, c, req.NodeID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	tasks, err := repoApp.Default().ClaimNodeTasks(ctx, req.NodeID, req.Limit)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": tasks})
}

func nodeTaskHeartbeat(ctx context.Context, c *app.RequestContext) {
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID   uint64 `json:"node_id"`
		Progress int    `json:"progress"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := authenticateNode(ctx, c, req.NodeID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := repoApp.Default().HeartbeatNodeTask(ctx, req.NodeID, taskID, req.Progress); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func nodeCommitTask(ctx context.Context, c *app.RequestContext) {
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NodeID  uint64          `json:"node_id"`
		Status  string          `json:"status"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := authenticateNode(ctx, c, req.NodeID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := repoApp.Default().CommitNodeTask(ctx, req.NodeID, taskID, req.Status, req.Message,
		string(req.Result))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task})
}

// nodeRepositoryFile 供 migrate 任务按清单拉取仓库文件。
func nodeRepositoryFile(ctx context.Context, c *app.RequestContext) {
	nodeID, err := strconv.ParseUint(strings.TrimSpace(c.Query("node_id")), 10, 64)
	if err != nil || nodeID == 0 {
		resp.BadRequest(c, "node_id is required")
		return
	}
	repositoryID, err := strconv.ParseUint(strings.TrimSpace(c.Query("repository_id")), 10, 64)
	if err != nil || repositoryID == 0 {
		resp.BadRequest(c, "repository_id is required")
		return
	}
	if err := authenticateNode(ctx, c, nodeID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	path, err := repoApp.Default().RepositoryFilePathForNode(ctx, nodeID, repositoryID, c.Query("path"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// ServeFileUncompressed：c.File 会按 Accept-Encoding 把已压缩的 RPM/附件再 gzip 一份写到同目录（<file>.hertzgzip），浪费 CPU 且发布目录膨胀。
	app.ServeFileUncompressed(c, path)
}
