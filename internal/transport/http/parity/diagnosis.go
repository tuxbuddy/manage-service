// diagnosis.go 远程内核诊断任务的 REST 入口（issue #9）：
//   - 控制台面：模板白名单 / 创建 / 列表 / 详情 / 取消 / 对账；
//   - agent 面：拉取（领取 + 卸载指令）与回传（结果 / probe_unload），
//     与 ops 域 pull/report 协议同构，manage-agent 可按同一模式接入。
package parity

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/app/biztools"
	diagnosisapp "github.com/tuxbuddy/manage-service/internal/app/diagnosis"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterDiagnosis 注册诊断任务控制台路由。
func RegisterDiagnosis(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/diagnosis-templates", listDiagnosisTemplates)
	// 业务工具目录（issue #4 边界）：ai-service 可发现、可按目录调用的
	// manage-service 业务工具清单。
	g.GET("/biztools", listBizTools)

	g.POST("/projects/:project_id/diagnosis-tasks", createDiagnosisTask)
	// 一次性审批凭证签发（manage-service#48）：高危诊断的审批载体——
	// 绑定 (action, 目标, 执行参数哈希, 过期)，创建时以 approval_token 消费。
	g.POST("/projects/:project_id/diagnosis-tasks/approvals", grantDiagnosisApproval)
	g.GET("/projects/:project_id/diagnosis-tasks", listDiagnosisTasks)
	g.GET("/diagnosis-tasks/:task_id", getDiagnosisTask)
	g.POST("/diagnosis-tasks/:task_id/cancel", cancelDiagnosisTask)
	g.POST("/diagnosis-tasks/:task_id/reconcile", reconcileDiagnosisTask)
}

func listDiagnosisTemplates(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	resp.Success(c, map[string]any{"list": diagnosisapp.Templates()})
}

func listBizTools(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	resp.Success(c, map[string]any{"list": biztools.List()})
}

type createDiagnosisTaskReq struct {
	AgentID     uint64          `json:"agent_id"`
	Template    string          `json:"template"`
	DurationSec int             `json:"duration_sec"`
	Params      json.RawMessage `json:"params"`
	Approved    bool            `json:"approved"`
	// ApprovalToken 一次性审批凭证（POST .../diagnosis-tasks/approvals 签发）；
	// 高危模板必须携带，携带时取代 approved 布尔位（manage-service#48）。
	ApprovalToken string `json:"approval_token"`
}

func createDiagnosisTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req createDiagnosisTaskReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Diagnosis.Create(ctx, user, projectID, diagnosisapp.CreateInput{
		AgentID: req.AgentID, Template: req.Template, DurationSec: req.DurationSec,
		Params: req.Params, Approved: req.Approved, ApprovalToken: req.ApprovalToken,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

// grantDiagnosisApprovalReq 签发入参（与创建的目标/参数字段同构）。
type grantDiagnosisApprovalReq struct {
	AgentID     uint64          `json:"agent_id"`
	Template    string          `json:"template"`
	DurationSec int             `json:"duration_sec"`
	Params      json.RawMessage `json:"params"`
}

// grantDiagnosisApproval 签发一次性审批凭证（manage-service#48）：审批
// 从布尔位升级为绑定执行参数哈希的凭证——创建请求必须回传同一组参数，
// 换参数 / 二次使用在消费处被拒。
func grantDiagnosisApproval(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req grantDiagnosisApprovalReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	grant, err := S().Diagnosis.GrantApproval(ctx, user, projectID, diagnosisapp.GrantInput{
		AgentID: req.AgentID, Template: req.Template,
		DurationSec: req.DurationSec, Params: req.Params,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"approval": grant})
}

func listDiagnosisTasks(ctx context.Context, c *app.RequestContext) {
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
	views, total, page, pageSize, err := S().Diagnosis.List(ctx, user, projectID,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20),
		strings.ToLower(strings.TrimSpace(c.Query("status"))),
		strings.ToLower(strings.TrimSpace(c.Query("template"))), agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, views, total, page, pageSize)
}

func getDiagnosisTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Diagnosis.Get(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func cancelDiagnosisTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Diagnosis.Cancel(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func reconcileDiagnosisTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Diagnosis.Reconcile(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

// ---- agent 面（agent 专用监听器；agent 协议鉴权）----

func pullAgentDiagnosisTasks(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().Diagnosis.Pull(ctx, agentID, queryInt(c, "limit", 5))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"list": result.List, "unload_directives": result.Unloads,
	})
}

func reportAgentDiagnosisTask(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Status          string                   `json:"status"`
		Message         string                   `json:"message"`
		ActualRuntimeMs int64                    `json:"actual_runtime_ms"`
		UnloadConfirmed bool                     `json:"unload_confirmed"`
		Evidence        json.RawMessage          `json:"evidence"`
		Artifact        diagnosisapp.ArtifactRef `json:"artifact"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Diagnosis.Report(ctx, agentID, taskID, diagnosisapp.ReportInput{
		Status: req.Status, Message: req.Message, ActualRuntimeMs: req.ActualRuntimeMs,
		UnloadConfirmed: req.UnloadConfirmed, Evidence: req.Evidence, Artifact: req.Artifact,
	}); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// PullAgentDiagnosisTasks 是 agent 专用监听器使用的导出入口。
func PullAgentDiagnosisTasks(ctx context.Context, c *app.RequestContext) {
	pullAgentDiagnosisTasks(ctx, c)
}

// ReportAgentDiagnosisTask 是 agent 专用监听器使用的导出入口。
func ReportAgentDiagnosisTask(ctx context.Context, c *app.RequestContext) {
	reportAgentDiagnosisTask(ctx, c)
}

// DiagnosisReaper 暴露给 bootstrap 的后台收割循环（issue #9）：
// 租约超时落 unknown（探针可能仍在采样，等待卸载确认），未领取超时
// 直接失败（探针从未挂载，无副作用）。
func DiagnosisReaper(ctx context.Context) { S().Diagnosis.RunReaper(ctx) }
