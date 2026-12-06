package parity

import (
	"context"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	auditsvc "github.com/yi-nology/manage-service/internal/app/audit"
	authsvc "github.com/yi-nology/manage-service/internal/app/auth"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/resp"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

func RegisterAudit(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/audit/logs", listAuditLogs)
	g.POST("/auth/password", ChangePassword)
	g.POST("/audit/browse", recordBrowse)
	g.GET("/permissions/menus", listMenus)
	g.GET("/permissions/check", checkPermission)
	g.GET("/permissions/allow", allowPermissions)
	g.GET("/users/:user_id/permissions", listUserPermissions)
	g.PUT("/users/:user_id/permissions", upsertUserPermission)
	g.DELETE("/users/:user_id/permissions", deleteUserPermission)
}

func listAuditLogs(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var userID uint64
	if raw := strings.TrimSpace(c.Query("user_id")); raw != "" {
		value, err := strconvParseUint(raw)
		if err != nil {
			resp.BadRequest(c, "user_id must be a positive integer")
			return
		}
		userID = value
	}
	svc := auditsvc.NewService()
	rows, total, err := svc.List(ctx, user, auditsvc.Filter{
		UserID: userID, Action: c.Query("action"), Path: c.Query("path"), Keyword: c.Query("keyword"),
		Page: queryInt(c, "page", 1), PageSize: queryInt(c, "page_size", 20),
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, queryInt(c, "page", 1), queryInt(c, "page_size", 20))
}

func recordBrowse(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		Path     string `json:"path"`
		ModuleID string `json:"module_id"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	auditsvc.NewService().Record(ctx, auditsvc.Entry{
		UserID: user.ID, Username: user.Username, Action: model.AuditActionBrowse,
		Method: "BROWSE", Path: req.Path, ModuleID: req.ModuleID,
		IP: c.ClientIP(), UserAgent: string(c.UserAgent()), Status: 200,
	})
	resp.Success(c, map[string]any{"ok": true})
}

func listMenus(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	menus, err := auditsvc.NewService().Menus(ctx, user)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": menus})
}

func checkPermission(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	path := strings.TrimSpace(c.Query("path"))
	if path == "" {
		resp.BadRequest(c, "path is required")
		return
	}
	allowed, err := auditsvc.NewService().HasPermission(ctx, user, path)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"allowed": allowed})
}

func allowPermissions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	paths, err := auditsvc.NewService().AllowPermissions(ctx, user)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": paths})
}

func listUserPermissions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if !user.IsSuperAdmin && user.ID != userID {
		resp.Fail(ctx, c, apperrors.Forbidden("super admin required"))
		return
	}
	rows, err := dao.NewAuditRepository().ListPermissions(ctx, userID)
	if err != nil {
		resp.Fail(ctx, c, apperrors.Wrap(apperrors.CodeDBError, "list permissions failed", err))
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func upsertUserPermission(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	if !user.IsSuperAdmin {
		resp.Fail(ctx, c, apperrors.Forbidden("super admin required"))
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Path    string   `json:"path"`
		Actions []string `json:"actions"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	req.Path = strings.TrimSpace(req.Path)
	if req.Path == "" {
		resp.BadRequest(c, "path is required")
		return
	}
	permission := &model.UserPermission{
		UserID: userID, Path: req.Path, Actions: strings.Join(req.Actions, ","),
		CreatedAt: time.Now().UTC(),
	}
	if err := dao.NewAuditRepository().UpsertPermission(ctx, permission); err != nil {
		resp.Fail(ctx, c, apperrors.Wrap(apperrors.CodeDBError, "save permission failed", err))
		return
	}
	resp.Success(c, map[string]any{"permission": permission})
}

func deleteUserPermission(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	if !user.IsSuperAdmin {
		resp.Fail(ctx, c, apperrors.Forbidden("super admin required"))
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	path := strings.TrimSpace(c.Query("path"))
	if path == "" {
		resp.BadRequest(c, "path is required")
		return
	}
	if err := dao.NewAuditRepository().DeletePermission(ctx, userID, path); err != nil {
		resp.Fail(ctx, c, apperrors.Wrap(apperrors.CodeDBError, "delete permission failed", err))
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// ChangePassword 修改当前登录用户密码。
func ChangePassword(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := authsvc.NewService().ChangePassword(ctx, user.ID, req.OldPassword, req.NewPassword); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}
