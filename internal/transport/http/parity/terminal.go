// terminal.go 远程终端 REST 面：
//   - 浏览器（控制台 JWT，路径不带 /agents/ 前缀避免误判为 agent 端点）：
//     POST /api/v1/terminal/sessions、GET /api/v1/terminal/sessions/:id、
//     POST .../input、GET .../output、POST .../close
//   - agent（X-Agent-Token；与 command-tasks 同构，注册在主监听器与 agent 监听器两面）：
//     GET  /api/v1/agents/:agent_id/terminal-work
//     POST /api/v1/agents/:agent_id/terminal-output
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	terminalapp "github.com/tuxbuddy/manage-service/internal/app/terminal"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterTerminal 注册浏览器侧远程终端路由（主监听器）。
func RegisterTerminal(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/terminal/sessions", createTerminalSession)
	g.GET("/terminal/sessions/:session_id", getTerminalSession)
	g.POST("/terminal/sessions/:session_id/input", inputTerminalSession)
	g.GET("/terminal/sessions/:session_id/output", outputTerminalSession)
	g.POST("/terminal/sessions/:session_id/close", closeTerminalSession)
}

// RegisterTerminalAgentMain 在主监听器上挂 agent 侧终端路由
// （agent 可能只连主监听器，与 command-tasks 同构）。
func RegisterTerminalAgentMain(h *server.Hertz) {
	h.GET("/api/v1/agents/:agent_id/terminal-work", pullAgentTerminalWork)
	h.POST("/api/v1/agents/:agent_id/terminal-output", reportAgentTerminalOutput)
}

// RegisterTerminalAgentRoutes 注册 agent 侧终端路由（agent 专用监听器）。
func RegisterTerminalAgentRoutes(ah *server.Hertz) {
	ah.GET("/api/v1/agents/:agent_id/terminal-work", pullAgentTerminalWork)
	ah.POST("/api/v1/agents/:agent_id/terminal-output", reportAgentTerminalOutput)
}

type terminalSessionReq struct {
	AgentID uint64 `json:"agent_id"`
}

func createTerminalSession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req terminalSessionReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if req.AgentID == 0 {
		resp.Fail(ctx, c, apperrors.BadRequest("agent_id is required"))
		return
	}
	view, err := terminalapp.Default().CreateSession(ctx, user, req.AgentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"session": view})
}

func getTerminalSession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := terminalapp.Default().GetSession(ctx, user, sessionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"session": view})
}

type terminalInputReq struct {
	Data string `json:"data"`
}

func inputTerminalSession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req terminalInputReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := terminalapp.Default().Input(ctx, user, sessionID, req.Data); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func outputTerminalSession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var afterID uint64
	if raw := strings.TrimSpace(c.Query("after_id")); raw != "" && raw != "0" {
		afterID, err = strconvParseUint(raw)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
	}
	view, err := terminalapp.Default().Output(ctx, user, sessionID, afterID,
		queryInt(c, "limit", 200), queryInt(c, "wait_ms", 0))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, view)
}

func closeTerminalSession(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	sessionID, err := pathID(c, "session_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := terminalapp.Default().Close(ctx, user, sessionID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// ---- agent 面 handler ----

func pullAgentTerminalWork(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// wait_ms（issue #95）：长轮询开关开启（TERMINAL_LONG_POLL_ENABLED）时
	// 生效，拉空挂起等待新工作；上限 25s 由服务层钳制。开关关闭或参数缺席
	// （0）时行为与现状一致——拉空即返回。
	work, err := terminalapp.Default().AgentWork(ctx, agentID,
		queryInt(c, "limit", 50), queryInt(c, "wait_ms", 0))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, work)
}

func reportAgentTerminalOutput(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req terminalapp.AgentOutput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := terminalapp.Default().AgentOutput(ctx, agentID, req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}
