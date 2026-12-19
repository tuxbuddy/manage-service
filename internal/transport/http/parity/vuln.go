// vuln.go CVE 发现面 REST 入口（TuxBuddy#32 分期 1，issue #112）：
//   - 列表 / 概览 / 扫描历史 / 节点维度列表：只读，不受扫描开关影响；
//   - 手动触发：受 vuln.scan_enabled 门控（关闭时返回明确错误提示）。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterVuln 注册漏洞管理路由。
func RegisterVuln(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/vulnerabilities", listVulnerabilities)
	g.GET("/projects/:project_id/vulnerabilities/summary", vulnerabilitySummary)
	g.GET("/projects/:project_id/vulnerabilities/scans", listVulnScans)
	g.POST("/projects/:project_id/vulnerabilities/scan", triggerVulnScan)
	g.GET("/agents/:agent_id/vulnerabilities", listAgentVulnerabilities)
	// 修复面（TuxBuddy#32 分期 2，issue #114）：计划预览只读；
	// 执行受 vuln.remediation_enabled 门控。
	g.GET("/agents/:agent_id/vulnerabilities/fix-plan", agentVulnFixPlan)
	g.POST("/agents/:agent_id/vulnerabilities/remediate", remediateAgentVulns)
}

func listVulnerabilities(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID := uint64(0)
	if raw := strings.TrimSpace(c.Query("agent_id")); raw != "" {
		if agentID, err = strconvParseUint(raw); err != nil {
			resp.Fail(ctx, c, err)
			return
		}
	}
	rows, total, page, pageSize, err := S().Vuln.ListFindings(ctx, user, projectID,
		strings.ToUpper(strings.TrimSpace(c.Query("severity"))),
		strings.ToLower(strings.TrimSpace(c.Query("status"))),
		agentID, strings.TrimSpace(c.Query("keyword")),
		queryInt(c, "page", 1), queryInt(c, "page_size", 50))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

func vulnerabilitySummary(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	summary, err := S().Vuln.Summary(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, summary)
}

func listVulnScans(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Vuln.ListScans(ctx, user, projectID, queryInt(c, "limit", 20))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func triggerVulnScan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	run, err := S().Vuln.TriggerScan(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"run": run})
}

func listAgentVulnerabilities(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Vuln.ListAgentFindings(ctx, user, agentID,
		strings.TrimSpace(c.Query("status")) != "all")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func agentVulnFixPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	plan, err := S().Vuln.FixPlan(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, plan)
}

func remediateAgentVulns(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		FindingIDs []uint64 `json:"finding_ids"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, packages, err := S().Vuln.Remediate(ctx, user, agentID, req.FindingIDs)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task, "packages": packages})
}
