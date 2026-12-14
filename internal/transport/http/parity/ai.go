// ai.go 旧 /api/v1/ai 兼容入口（issue #4：AI 收敛到 ai-service）。
//
// manage-service 不再维护自建 LLM 会话/模型调用主链路：本文件的端点全部
// 是**转发适配器**——会话/模型/建议问题转发 ai-service（/api/v2/ai），SSE
// 事件翻译回旧契约；迁移前创建的本地会话（数字 id）保留只读/删除兼容；
// 会话附件维持本地兼容存储（用户数据不迁移、不删除）。
//
// 每个入口都带废弃标记响应头（Deprecation/Sunset/X-Deprecated-Note）并按
// 路由标签计数（legacy_adapter_ai_requests_total，下线决策依据）。
// 会话/审计关联方式见 docs/AI_CONVERGENCE.md。
package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/oekit/concurrency/async"

	aiapp "github.com/tuxbuddy/manage-service/internal/app/ai"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/transport/legacymetrics"
)

var _ = repoapp.Default

// deprecationHeaders 旧 AI 接口的废弃标记（给出计划下线时间，便于调用方
// 迁移；正式下线日期随 ai-service 覆盖度在 docs/AI_CONVERGENCE.md 公示）。
func deprecationHeaders(c *app.RequestContext) {
	c.Header("Deprecation", "true")
	c.Header("Sunset", "Wed, 30 Jun 2027 00:00:00 GMT")
	c.Header("X-Deprecated-Note",
		"forwarded to ai-service /api/v2/ai; see docs/AI_CONVERGENCE.md")
}

// RegisterAI 注册旧 /api/v1/ai 兼容入口。
func RegisterAI(h *server.Hertz) {
	g := h.Group("/api/v1/ai")
	g.GET("/config", aiConfig)
	g.GET("/models", legacyAIMetrics("ai_models", aiModels))
	g.GET("/suggestions", legacyAIMetrics("ai_suggestions", aiSuggestions))
	g.GET("/sessions", legacyAIMetrics("ai_sessions_list", listAISessions))
	g.GET("/sessions/search", legacyAIMetrics("ai_sessions_search", searchAISessions))
	g.POST("/sessions", legacyAIMetrics("ai_sessions_create", createAISession))
	g.GET("/sessions/:session_id", legacyAIMetrics("ai_sessions_get", getAISession))
	g.DELETE("/sessions/:session_id", legacyAIMetrics("ai_sessions_delete", deleteAISession))
	g.POST("/sessions/:session_id/cancel", legacyAIMetrics("ai_sessions_cancel", cancelAI))
	g.GET("/sessions/:session_id/summary", legacyAIMetrics("ai_sessions_summary", summaryAI))
	g.POST("/sessions/:session_id/attachments", legacyAIMetrics("ai_attachment_upload", uploadAIAttachment))
	g.GET("/sessions/:session_id/attachments", legacyAIMetrics("ai_attachment_list", listAIAttachments))
	g.GET("/attachments/:attachment_id/download", legacyAIMetrics("ai_attachment_download", downloadAIAttachment))
	g.DELETE("/attachments/:attachment_id", legacyAIMetrics("ai_attachment_delete", deleteAIAttachment))
	g.POST("/chat", legacyAIMetrics("ai_chat", aiChat))
}

// legacyAIMetrics 包装旧 AI 入口：打废弃标记头 + 按路由计数。
func legacyAIMetrics(route string, handler app.HandlerFunc) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		deprecationHeaders(c)
		handler(ctx, c)
		// 计数以响应码兜底：2xx=ok，5xx=upstream_error，其余=error。
		result := "error"
		switch code := c.Response.StatusCode(); {
		case code >= 200 && code < 300:
			result = "ok"
		case code >= 500:
			result = "upstream_error"
		}
		legacymetrics.CountLegacyAI(route, result)
	}
}

// ---- 配置/目录 ----

func aiConfig(ctx context.Context, c *app.RequestContext) {
	deprecationHeaders(c)
	svc := aiapp.Default()
	resp.Success(c, map[string]any{
		"configured": svc.Configured(),
		"model":      svc.Model(),
		// 收敛提示：新对话请走 ai-service /api/v2/ai（控制台已切换）。
		"provider": "ai-service",
	})
}

func aiModels(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	svc := aiapp.Default()
	data, err := svc.ForwardModels(ctx, authsvc.TokenFrom(ctx))
	if err != nil {
		if !svc.Configured() {
			// 未配置时维持旧语义：返回当前（空）模型列表。
			resp.Success(c, map[string]any{"list": []map[string]string{{"id": svc.Model()}}})
			return
		}
		_ = user
		resp.Fail(ctx, c, err)
		return
	}
	// v2 返回 {models|list: [...]}，旧契约 {list: [{id}]}：归一形态。
	var payload map[string]any
	_ = json.Unmarshal(data, &payload)
	items, _ := payload["models"].([]any)
	if items == nil {
		items, _ = payload["list"].([]any)
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case map[string]any:
			out = append(out, v)
		case string:
			out = append(out, map[string]any{"id": v})
		}
	}
	resp.Success(c, map[string]any{"list": out})
}

func aiSuggestions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	svc := aiapp.Default()
	data, err := svc.ForwardSuggestions(ctx, authsvc.TokenFrom(ctx))
	if err != nil {
		if !svc.Configured() {
			// 未配置时维持旧语义：静态建议列表。
			resp.Success(c, map[string]any{"list": []string{
				"帮我分析当前项目里的 Agent 离线原因",
				"这个仓库最近一次同步失败可能是什么原因？",
				"给我一条排查磁盘满的命令",
				"如何把一台新机器接入当前项目？",
			}})
			return
		}
		_ = user
		resp.Fail(ctx, c, err)
		return
	}
	// v2 {questions: [{question, category}]} → 旧契约 {list: [string]}。
	var payload struct {
		Questions []struct {
			Question string `json:"question"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(data, &payload)
	list := make([]string, 0, len(payload.Questions))
	for _, item := range payload.Questions {
		list = append(list, item.Question)
	}
	resp.Success(c, map[string]any{"list": list})
}

// ---- 会话：转发 ai-service，本地数字 id（迁移前存量）兜底 ----

// legacySessionID 判断是否本地存量会话 id（迁移前为数字自增）。
func legacySessionID(raw string) (uint64, bool) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}
	return id, true
}

func listAISessions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	svc := aiapp.Default()
	// ai-service 未配置：回落本地只读存量（迁移前行为）。
	if !svc.Configured() {
		rows, err := svc.ListSessionsLocal(ctx, user)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, map[string]any{"list": rows})
		return
	}
	data, err := svc.ForwardListSessions(ctx, authsvc.TokenFrom(ctx),
		queryInt(c, "limit", 30), queryInt(c, "offset", 0))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": aiapp.MapRemoteSessions(data)})
}

func searchAISessions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	svc := aiapp.Default()
	if !svc.Configured() {
		rows, err := svc.SearchSessionsLocal(ctx, user, c.Query("keyword"))
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, map[string]any{"list": rows})
		return
	}
	data, err := svc.ForwardSearchSessions(ctx, authsvc.TokenFrom(ctx),
		c.Query("keyword"), queryInt(c, "limit", 30))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": aiapp.MapRemoteSessions(data)})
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
	_ = user
	svc := aiapp.Default()
	// issue #61：未接入 ai-service 时不再返回 code:0 + id=0 的假成功——会话
	// 既没落库、客户端拿 /sessions/0/messages 也必然失败。写操作型接口必须
	// 显式失败（503），让前端按 configured 状态禁用旧入口而不是踩空。
	// 已配置路径不变：ai-service 的会话由首次 /chat 隐式创建（无独立 create
	// 端点），旧客户端「先建会话再对话」流程继续可用——这里返回占位视图
	// （id=0），旧客户端把 id=0 传给 /chat 时由上游建会话并通过 session
	// 事件回传真实 id。
	if !svc.Configured() {
		resp.Fail(ctx, c, apperrors.New(apperrors.CodeServiceUnavailable,
			"AI is not configured (set AI_SERVICE_BASE_URL)"))
		return
	}
	resp.Success(c, map[string]any{"session": map[string]any{
		"id": 0, "title": strings.TrimSpace(req.Title), "project_id": req.ProjectID,
		"created_at": nowRFC3339(), "updated_at": nowRFC3339(),
	}})
}

func getAISession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	raw := strings.TrimSpace(c.Param("session_id"))
	svc := aiapp.Default()
	// 本地数字 id：先查只读存量（迁移前会话），缺失再转发上游。
	if id, isLegacy := legacySessionID(raw); isLegacy {
		session, messages, err := svc.GetSessionLocal(ctx, user, id)
		if err == nil {
			resp.Success(c, map[string]any{"session": session, "messages": messages})
			return
		}
		if !svc.Configured() {
			resp.Fail(ctx, c, err)
			return
		}
	}
	if !svc.Configured() {
		resp.Fail(ctx, c, apperrors.NotFound("session not found"))
		return
	}
	data, err := svc.ForwardGetSession(ctx, authsvc.TokenFrom(ctx), raw)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"remote": json.RawMessage(data)})
}

func deleteAISession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	raw := strings.TrimSpace(c.Param("session_id"))
	svc := aiapp.Default()
	if id, isLegacy := legacySessionID(raw); isLegacy {
		// 本地存量：按迁移前语义本地删除（含附件文件）。
		if err := svc.DeleteSessionLocal(ctx, user, id); err == nil {
			resp.Success(c, map[string]any{"ok": true})
			return
		} else if !svc.Configured() {
			resp.Fail(ctx, c, err)
			return
		}
	}
	if !svc.Configured() {
		resp.Fail(ctx, c, apperrors.NotFound("session not found"))
		return
	}
	if err := svc.ForwardDeleteSession(ctx, authsvc.TokenFrom(ctx), raw); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func cancelAI(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	raw := strings.TrimSpace(c.Param("session_id"))
	svc := aiapp.Default()
	if !svc.Configured() {
		// 未配置：迁移前语义为「进程内取消注册表」，主链路移除后无在途
		// 流可取消，直接幂等成功。
		_ = user
		resp.Success(c, map[string]any{"cancelled": false})
		return
	}
	data, err := svc.ForwardCancelChat(ctx, authsvc.TokenFrom(ctx), raw)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var result struct {
		CancelRequested bool `json:"cancel_requested"`
	}
	_ = json.Unmarshal(data, &result)
	resp.Success(c, map[string]any{"cancelled": result.CancelRequested})
}

func summaryAI(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	raw := strings.TrimSpace(c.Param("session_id"))
	svc := aiapp.Default()
	if id, isLegacy := legacySessionID(raw); isLegacy {
		summary, err := svc.SummaryLocal(ctx, user, id)
		if err == nil {
			resp.Success(c, summary)
			return
		}
		if !svc.Configured() {
			resp.Fail(ctx, c, err)
			return
		}
	}
	if !svc.Configured() {
		resp.Fail(ctx, c, apperrors.NotFound("session not found"))
		return
	}
	data, err := svc.ForwardSessionSummary(ctx, authsvc.TokenFrom(ctx), raw)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"remote": json.RawMessage(data)})
}

// ---- 附件：本地兼容存储（用户数据不迁移、不删除）----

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

// ---- chat：SSE 转发 + 事件翻译 ----

func aiChat(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req aiapp.ChatInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	svc := aiapp.Default()
	if !svc.Configured() {
		resp.Fail(ctx, c, fmt.Errorf("AI is not configured (set AI_SERVICE_BASE_URL)"))
		return
	}
	c.SetContentType("text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	reader, writer := io.Pipe()
	c.SetBodyStream(reader, -1)
	async.GoSafeLabeled("ai-sse-forward", func() {
		defer writer.Close()
		emit := func(event string, payload any) error {
			data, _ := json.Marshal(payload)
			if event == "" {
				_, err := fmt.Fprintf(writer, "data: %s\n\n", data)
				return err
			}
			_, err := fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event, data)
			return err
		}
		chatErr := svc.ProxyChat(context.Background(), authsvc.TokenFrom(ctx), user, req, emit)
		if chatErr != nil {
			errData, _ := json.Marshal(map[string]string{"error": chatErr.Error()})
			_, _ = fmt.Fprintf(writer, "event: error\ndata: %s\n\n", errData)
		}
		_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
	})
}

// countAI 兼容入口的补充计数形态：供需要在 handler 内区分上游错误类别
// 的入口使用（当前主路径用 legacyAIMetrics 的响应码口径）。

// ---- 仓库 AI 分析（业务数据本地保留，LLM 转发 ai-service）----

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
	session, answer, analysis, err := aiapp.Default().AnalyzeRepository(ctx, user,
		authsvc.TokenFrom(ctx), repositoryID)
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

func nowRFC3339() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

var _ = repoapp.Default
