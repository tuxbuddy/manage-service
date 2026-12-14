package parity

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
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
	g.GET("/users/:user_id", GetUser)
	g.PATCH("/users/:user_id", UpdateUser)
	g.DELETE("/users/:user_id", DeleteUser)
	g.POST("/users/:user_id/password", ResetUserPassword)
	// 吊销该用户名下全部有效 JWT（issue #32 管理员吊销面）。
	g.POST("/users/:user_id/revoke-tokens", RevokeUserTokens)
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
	// 时间范围：原版操作记录页有「时间」筛选，DAO/Service 本就支持 From/To，
	// 但 HTTP 层一直没解析这两个参数，页面也传不上来，这里补齐。
	from, err := parseTime(c.Query("from"))
	if err != nil {
		resp.BadRequest(c, "from must be unix seconds or RFC3339")
		return
	}
	to, err := parseTime(c.Query("to"))
	if err != nil {
		resp.BadRequest(c, "to must be unix seconds or RFC3339")
		return
	}
	// issue #33：主体 / 语义动作 / 请求标识过滤 + 游标翻页（after_id，
	// id DESC 稳定全序）。high_risk=1 按高危动作集过滤（判据 2）。
	afterID := uint64(0)
	if raw := strings.TrimSpace(c.Query("after_id")); raw != "" {
		id, err := strconvParseUint(raw)
		if err != nil {
			resp.BadRequest(c, "after_id must be a positive integer")
			return
		}
		afterID = id
	}
	highRisk := strings.TrimSpace(c.Query("high_risk")) == "1" ||
		strings.EqualFold(strings.TrimSpace(c.Query("high_risk")), "true")

	page, pageSize := auditPaging(c)
	svc := S().Audit
	rows, total, err := svc.List(ctx, user, auditsvc.Filter{
		UserID: userID, Action: c.Query("action"), Path: c.Query("path"), Keyword: c.Query("keyword"),
		From: timePtr(from), To: timePtr(to),
		Page: page, PageSize: pageSize,
		ActorType:      strings.TrimSpace(c.Query("actor_type")),
		ActorID:        strings.TrimSpace(c.Query("actor_id")),
		SemanticAction: strings.TrimSpace(c.Query("semantic_action")),
		HighRisk:       highRisk,
		RequestID:      strings.TrimSpace(c.Query("request_id")),
		AfterID:        afterID,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// 游标模式：返回剩余行 + next_after_id（下一页取 id < 最小 id），
	// 不回 page/total（游标语义下 total 是剩余总数，混排会误导前端）。
	if afterID > 0 {
		next := uint64(0)
		if len(rows) > 0 {
			next = rows[len(rows)-1].ID
		}
		resp.Success(c, map[string]any{"list": auditLogViews(rows), "next_after_id": next})
		return
	}
	// 回显归一后的分页参数：此前直接把请求值写回，page_size=500 时响应写 500
	// 而实际只返回 20 条，前端分页器会把总页数算错。
	resp.Page(c, auditLogViews(rows), total, page, pageSize)
}

// auditLogRow 审计列表行视图（issue #64 期望 5）：model 字段原样之外补
// user_name 别名——此前操作人只有 username 键，按 user_name 读取的消费方
// （操作记录页「操作人」列）恒为空。落库侧操作人本就有值（审计中间件从
// RequireAuth 注入的登录用户取 Username），纯响应键名缺口，别名补齐。
type auditLogRow struct {
	model.AuditLog
	UserName string `json:"user_name"`
}

// auditLogViews model 行 → 列表视图（user_name 别名）。
func auditLogViews(rows []*model.AuditLog) []auditLogRow {
	out := make([]auditLogRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, auditLogRow{AuditLog: *row, UserName: row.Username})
	}
	return out
}

// timePtr 把零值时间转成 nil（DAO 用 nil 表示「不限」），非零值取地址。
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// auditPaging 归一审计日志的分页参数，与 DAO 的裁剪口径保持一致。
func auditPaging(c *app.RequestContext) (page, pageSize int) {
	page = queryInt(c, "page", 1)
	pageSize = queryInt(c, "page_size", 20)
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}
	return page, pageSize
}

func recordBrowse(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	// issue #67：与 /audit/logs 同一套时间窗校验——browse 携带 from/to 时
	// 倒置同样必须 400（窗口参数非必需，缺省仍是不记窗口的浏览留痕）。
	from, err := parseTime(c.Query("from"))
	if err != nil {
		resp.BadRequest(c, "from must be unix seconds or RFC3339")
		return
	}
	to, err := parseTime(c.Query("to"))
	if err != nil {
		resp.BadRequest(c, "to must be unix seconds or RFC3339")
		return
	}
	if err := auditsvc.ValidateWindow(timePtr(from), timePtr(to)); err != nil {
		resp.Fail(ctx, c, err)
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
	S().Audit.Record(ctx, auditsvc.Entry{
		UserID: user.ID, Username: user.Username, Action: model.AuditActionBrowse,
		Method: "BROWSE", Path: req.Path, ModuleID: req.ModuleID,
		IP:           c.ClientIP(),
		RemoteAddr:   authmw.RemoteAddrHost(c),
		ForwardedFor: strings.TrimSpace(string(c.GetHeader("X-Forwarded-For"))),
		UserAgent:    string(c.UserAgent()), Status: 200,
		Detail:    fmt.Sprintf(`{"human":"browse %s","module_id":%q}`, req.Path, req.ModuleID),
		ActorType: model.ActorTypeUser, ActorID: strconv.FormatUint(user.ID, 10),
	})
	resp.Success(c, map[string]any{"ok": true})
}

func listMenus(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	menus, err := S().Audit.Menus(ctx, user)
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
	allowed, err := S().Audit.HasPermission(ctx, user, path)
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
	paths, err := S().Audit.AllowPermissions(ctx, user)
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
	if err := authsvc.Default().ChangePassword(ctx, user.ID, req.OldPassword, req.NewPassword); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// UpdateUser 修改用户资料/角色/状态（仅超管）。
// GetUser 返回单个用户。
func GetUser(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := authsvc.Default().GetUser(ctx, operator, userID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"user": view})
}

func UpdateUser(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Username     *string `json:"username"`
		DisplayName  *string `json:"display_name"`
		IsSuperAdmin *bool   `json:"is_super_admin"`
		Status       *int8   `json:"status"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := authsvc.Default().UpdateUser(ctx, operator, userID, req.DisplayName, req.Username,
		req.IsSuperAdmin, req.Status)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"user": view})
}

// DeleteUser 删除用户（仅超管）。
func DeleteUser(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := authsvc.Default().DeleteUser(ctx, operator, userID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// RevokeUserTokens 超管吊销某用户名下全部有效令牌（issue #32 判据 2
// 「管理员吊销」，即时生效）：普通用户仅可吊销自己（等价全端登出）。
// 返回被吊销的令牌数；幂等——无在册令牌时返回 0。
func RevokeUserTokens(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	revoked, err := authsvc.Default().RevokeUserTokens(ctx, operator, userID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"revoked": revoked})
}

// ResetUserPassword 超管重置密码。
func ResetUserPassword(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		NewPassword string `json:"new_password"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := authsvc.Default().ResetPassword(ctx, operator, userID, req.NewPassword); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}
