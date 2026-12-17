// relay.go 中继节点配置的 REST 入口（r31）：
//
//   - 节点配置面：项目内列表 / 创建 / 详情 / 更新 / 删除（项目管理员）；
//   - 下发面：apply 把配置渲染成 relay 插件清单，经 plugin_action configure
//     下发到绑定 agent；yaml 返回与 apply 完全一致的下发内容供页面预览。
package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	relayapp "github.com/tuxbuddy/manage-service/internal/app/relay"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterRelay 注册中继节点配置路由。
func RegisterRelay(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/relay/nodes", listRelayNodes)
	g.POST("/projects/:project_id/relay/nodes", createRelayNode)
	g.GET("/relay/nodes/:id", getRelayNode)
	g.PUT("/relay/nodes/:id", updateRelayNode)
	g.DELETE("/relay/nodes/:id", deleteRelayNode)
	g.POST("/relay/nodes/:id/apply", applyRelayNode)
	g.GET("/relay/nodes/:id/yaml", relayNodeYAML)
	// 控制面签发证书（manage-service#81；开关关闭时 handler 返回 disabled 错误）。
	g.GET("/relay/nodes/:id/certificate", relayCertificateStatus)
	g.POST("/relay/nodes/:id/certificate/issue", issueRelayCertificate)
	g.POST("/relay/nodes/:id/certificate/renew", renewRelayCertificate)
	g.POST("/relay/nodes/:id/certificate/revoke", revokeRelayCertificate)
	// agent 专用取证书包（含私钥/CRL；走 IsAgentEndpoint + X-Agent-Token）。
	g.GET("/agents/:agent_id/relay-certificates/:cert_id", GetAgentRelayCertificate)
	// 中继 ACL 规则与 OPEN 审计查询（manage-service#82）。
	g.GET("/projects/:project_id/relay/acl", listRelayACL)
	g.POST("/projects/:project_id/relay/acl", createRelayACL)
	g.PUT("/relay/acl/:id", updateRelayACL)
	g.DELETE("/relay/acl/:id", deleteRelayACL)
	g.GET("/projects/:project_id/relay/audit", listRelayOpenAudit)
	// manage-service 内置中继入口（manage-service#83）：配置读写热生效 + 管理 API 反代。
	g.GET("/projects/:project_id/relay/ingress", getRelayIngress)
	g.PUT("/projects/:project_id/relay/ingress", updateRelayIngress)
	g.Any("/projects/:project_id/relay/ingress/proxy/*path", proxyRelayIngress)
}

func listRelayNodes(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, err := S().Relay.List(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"list":                  views,
		"cert_issuance_enabled": S().Relay.CertIssuanceEnabled(),
		"acl_enabled":           S().Relay.ACLEnabled(),
		"audit_enabled":         S().Relay.AuditEnabled(),
		"ingress_enabled":       S().Relay.IngressEnabled(),
	})
}

func createRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req relayapp.NodeInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.Create(ctx, user, projectID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": view})
}

func getRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.Get(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"node":                  view,
		"cert_issuance_enabled": S().Relay.CertIssuanceEnabled(),
		"acl_enabled":           S().Relay.ACLEnabled(),
		"audit_enabled":         S().Relay.AuditEnabled(),
		"ingress_enabled":       S().Relay.IngressEnabled(),
	})
}

func updateRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req relayapp.NodeInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.Update(ctx, user, id, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"node": view})
}

func deleteRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Relay.Delete(ctx, user, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func applyRelayNode(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := S().Relay.Apply(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, viewErr := S().Relay.Get(ctx, user, id)
	if viewErr != nil {
		view = nil
	}
	resp.Success(c, map[string]any{"task": task, "node": view})
}

func relayNodeYAML(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	content, err := S().Relay.YAML(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"yaml": content})
}

func relayCertificateStatus(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	status, err := S().Relay.CertificateStatus(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"certificate": status})
}

func issueRelayCertificate(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().Relay.IssueCertificate(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"certificate": result.Certificate,
		"task":        result.Task,
		"node":        result.Node,
	})
}

func renewRelayCertificate(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().Relay.RenewCertificate(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"certificate": result.Certificate,
		"task":        result.Task,
		"node":        result.Node,
	})
}

func revokeRelayCertificate(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	status, err := S().Relay.RevokeCertificate(ctx, user, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"certificate": status})
}

// GetAgentRelayCertificate 是 agent 专用证书包接口：需 X-Agent-Token 且
// 证书归属路径 agent_id（RequireAgentAuth 校验），控制台用户 JWT 不适用。
func GetAgentRelayCertificate(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	certID, err := pathID(c, "cert_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	bundle, err := S().Relay.CertificateBundleForAgent(ctx, agentID, certID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, bundle)
}
