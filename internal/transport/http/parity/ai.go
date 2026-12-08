package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/oekit/concurrency/async"

	aiapp "github.com/tuxbuddy/manage-service/internal/app/ai"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

func RegisterAI(h *server.Hertz) {
	g := h.Group("/api/v1/ai")
	g.GET("/config", aiConfig)
	g.GET("/models", func(_ context.Context, c *app.RequestContext) {
		resp.Success(c, map[string]any{"list": []map[string]string{{"id": aiapp.Default().Model()}}})
	})
	g.GET("/suggestions", func(_ context.Context, c *app.RequestContext) {
		resp.Success(c, map[string]any{"list": []string{
			"帮我分析当前项目里的 Agent 离线原因",
			"这个仓库最近一次同步失败可能是什么原因？",
			"给我一条排查磁盘满的命令",
			"如何把一台新机器接入当前项目？",
		}})
	})
	g.GET("/sessions", listAISessions)
	g.GET("/sessions/search", searchAISessions)
	g.POST("/sessions", createAISession)
	g.GET("/sessions/:session_id", getAISession)
	g.DELETE("/sessions/:session_id", deleteAISession)
	g.POST("/sessions/:session_id/cancel", cancelAI)
	g.GET("/sessions/:session_id/summary", summaryAI)
	g.POST("/sessions/:session_id/attachments", uploadAIAttachment)
	g.GET("/sessions/:session_id/attachments", listAIAttachments)
	g.GET("/attachments/:attachment_id/download", downloadAIAttachment)
	g.DELETE("/attachments/:attachment_id", deleteAIAttachment)
	g.POST("/chat", aiChat)
}

func uploadAIAttachment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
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
	attachment, err := aiapp.Default().UploadAttachment(ctx, user, sessionID,
		header.Filename, header.Header.Get("Content-Type"), header.Size, file)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"attachment": attachment})
}

func listAIAttachments(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := aiapp.Default().ListAttachments(ctx, user, sessionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func downloadAIAttachment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	attachmentID, err := pathID(c, "attachment_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	attachment, err := aiapp.Default().GetAttachment(ctx, user, attachmentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", attachment.Filename))
	// ServeFileUncompressed：c.File 会按 Accept-Encoding 把已压缩的 RPM/附件再 gzip 一份写到同目录（<file>.hertzgzip），浪费 CPU 且发布目录膨胀。
	app.ServeFileUncompressed(c, attachment.StoragePath)
}

func deleteAIAttachment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	attachmentID, err := pathID(c, "attachment_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := aiapp.Default().DeleteAttachment(ctx, user, attachmentID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func aiConfig(ctx context.Context, c *app.RequestContext) {
	svc := aiapp.Default()
	resp.Success(c, map[string]any{"configured": svc.Configured(), "model": svc.Model()})
}

func listAISessions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	rows, err := aiapp.Default().ListSessions(ctx, user)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createAISession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		ProjectID uint64 `json:"project_id"`
		Title     string `json:"title"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := aiapp.Default().CreateSession(ctx, user, req.ProjectID, req.Title)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"session": view})
}

func getAISession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	session, messages, err := aiapp.Default().GetSession(ctx, user, sessionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"session": session, "messages": messages})
}

func deleteAISession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := aiapp.Default().DeleteSession(ctx, user, sessionID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func aiChat(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		SessionID     uint64   `json:"session_id"`
		ProjectID     uint64   `json:"project_id"`
		Title         string   `json:"title"`
		Message       string   `json:"message"`
		AttachmentIDs []uint64 `json:"attachment_ids"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	svc := aiapp.Default()
	if !svc.Configured() {
		resp.Fail(ctx, c, fmt.Errorf("AI is not configured (set AI_BASE_URL)"))
		return
	}
	sessionID := req.SessionID
	if sessionID == 0 {
		session, err := svc.CreateSession(ctx, user, req.ProjectID, req.Title)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		sessionID = session.ID
	}
	c.SetContentType("text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	reader, writer := io.Pipe()
	c.SetBodyStream(reader, -1)
	async.GoSafeLabeled("ai-sse-stream", func() {
		defer writer.Close()
		payload, _ := json.Marshal(map[string]any{"session_id": sessionID})
		_, _ = fmt.Fprintf(writer, "event: session\ndata: %s\n\n", payload)
		emit := func(chunk string) error {
			data, _ := json.Marshal(map[string]string{"delta": chunk})
			_, err := fmt.Fprintf(writer, "data: %s\n\n", data)
			return err
		}
		if err := svc.StreamChat(context.Background(), user, sessionID, req.Message, req.AttachmentIDs, emit); err != nil {
			errData, _ := json.Marshal(map[string]string{"error": err.Error()})
			_, _ = fmt.Fprintf(writer, "event: error\ndata: %s\n\n", errData)
		}
		_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
	})
}

// RepositoryAIAnalysis 处理仓库诊断分析。
func RepositoryAIAnalysis(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	session, answer, analysis, err := aiapp.Default().AnalyzeRepository(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"session": session, "answer": answer, "analysis": analysis})
}

// RepositoryAIContext 返回拼装好的仓库诊断上下文。
func RepositoryAIContext(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	contextText, err := aiapp.Default().RepositoryContext(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"context": contextText})
}

func listRepositoryAnalyses(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := aiapp.Default().ListRepositoryAnalyses(ctx, user, repositoryID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func getRepositoryAnalysis(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	repositoryID, err := pathID(c, "repository_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	analysisID, err := pathID(c, "analysis_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := repoapp.Default().GetAnalysis(ctx, user, repositoryID, analysisID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"analysis": row})
}

func feedbackRepositoryAnalysis(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	analysisID, err := pathID(c, "analysis_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Feedback string `json:"feedback"`
		Rating   int    `json:"rating"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := aiapp.Default().FeedbackRepositoryAnalysis(ctx, user, analysisID,
		req.Feedback, req.Rating)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"analysis": view})
}

func searchAISessions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	rows, err := aiapp.Default().SearchSessions(ctx, user, c.Query("keyword"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func cancelAI(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"cancelled": aiapp.Default().Cancel(user, sessionID)})
}

func summaryAI(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	summary, err := aiapp.Default().SessionSummary(ctx, user, sessionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, summary)
}
