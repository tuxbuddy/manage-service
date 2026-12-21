// serviceaccount.go 服务账号（API Key）管理端点（issue #17）。
//
// 签发 / 列表 / 详情 / 吊销 / 轮换：明文密钥只在创建与轮换的响应里出现
// 一次，列表与详情只回 key_prefix。全部仅超管（服务层再校验一层），
// 且拒绝以 X-API-Key 调用（机器凭据不得自我复制/管理）。
package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterServiceAccounts 注册服务账号管理路由（仅主监听器）。
func RegisterServiceAccounts(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/service-accounts", CreateServiceAccount)
	g.GET("/service-accounts", ListServiceAccounts)
	g.GET("/service-accounts/:id", GetServiceAccount)
	g.POST("/service-accounts/:id/revoke", RevokeServiceAccount)
	g.POST("/service-accounts/:id/rotate", RotateServiceAccount)
}

// requireHumanSuperAdmin 服务账号管理面的统一入口校验：人类超管 + 明确
// 拒绝 API Key 调用（scope=admin 的机器凭据也不得管理凭据本身，防
// 「一把泄露的 key 自我复制出更多 key」）。
func requireHumanSuperAdmin(ctx context.Context, c *app.RequestContext) (*authsvc.Service, bool) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return nil, false
	}
	if _, isServiceAccount := authsvc.ServiceAccountFrom(ctx); isServiceAccount {
		resp.Fail(ctx, c, forbidden("service accounts cannot manage service accounts"))
		return nil, false
	}
	if !operator.IsSuperAdmin {
		resp.Fail(ctx, c, forbidden("super admin required"))
		return nil, false
	}
	return authsvc.Default(), true
}

// CreateServiceAccount 处理 POST /api/v1/service-accounts：
// 创建服务账号并**一次性**返回明文密钥（key 字段；此后无法再取回）。
func CreateServiceAccount(ctx context.Context, c *app.RequestContext) {
	auth, ok := requireHumanSuperAdmin(ctx, c)
	if !ok {
		return
	}
	var req struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		ProjectID   uint64   `json:"project_id"`
		Scopes      []string `json:"scopes"`
		TTLHours    int      `json:"ttl_hours"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	operator, _ := currentUser(ctx)
	view, plaintext, err := auth.CreateServiceAccount(ctx, operator, authsvc.CreateServiceAccountInput{
		Name:        req.Name,
		Description: req.Description,
		ProjectID:   req.ProjectID,
		Scopes:      req.Scopes,
		TTLHours:    req.TTLHours,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// 明文只出现这一次：响应里同时给出 key 与「保存即丢弃」的提示。
	resp.Success(c, map[string]any{
		"service_account": view,
		"key":             plaintext,
		"key_notice":      "save this key now; it is stored hashed and cannot be retrieved again",
	})
}

// ListServiceAccounts 处理 GET /api/v1/service-accounts：分页列出
// （只回前缀），支持 keyword 与 project_id 过滤。
func ListServiceAccounts(ctx context.Context, c *app.RequestContext) {
	auth, ok := requireHumanSuperAdmin(ctx, c)
	if !ok {
		return
	}
	operator, _ := currentUser(ctx)
	projectID, err := queryProjectID(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, total, page, pageSize, err := auth.ListServiceAccounts(ctx, operator,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20),
		string(c.Query("keyword")), projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, views, total, page, pageSize)
}

// GetServiceAccount 处理 GET /api/v1/service-accounts/:id。
func GetServiceAccount(ctx context.Context, c *app.RequestContext) {
	auth, ok := requireHumanSuperAdmin(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	operator, _ := currentUser(ctx)
	view, err := auth.GetServiceAccount(ctx, operator, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"service_account": view})
}

// RevokeServiceAccount 处理 POST /api/v1/service-accounts/:id/revoke：
// 即时吊销（幂等，重复吊销仍成功）。
func RevokeServiceAccount(ctx context.Context, c *app.RequestContext) {
	auth, ok := requireHumanSuperAdmin(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	operator, _ := currentUser(ctx)
	if err := auth.RevokeServiceAccount(ctx, operator, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// RotateServiceAccount 处理 POST /api/v1/service-accounts/:id/rotate：
// 换发新密钥（旧明文立即失效），新明文同样只返回一次。
func RotateServiceAccount(ctx context.Context, c *app.RequestContext) {
	auth, ok := requireHumanSuperAdmin(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	operator, _ := currentUser(ctx)
	view, plaintext, err := auth.RotateServiceAccount(ctx, operator, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"service_account": view,
		"key":             plaintext,
		"key_notice":      "the previous key stopped working immediately; save this key now",
	})
}
