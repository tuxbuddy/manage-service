// fallback.go 统一「未知路由 / 方法不匹配」的错误出口（issue #77）。
//
// 背景：hertz 引擎缺省对未命中路由直接回纯文本 "Not Found"、方法不匹配
// （HandleMethodNotAllowed=false）也回 404——与业务接口的
// {code,message,trace_id} JSON 信封不一致，前端只能走「未知错误」兜底，
// 且 trace_id 只在响应头里，排障时与响应体对不上号。
//
// 这里注册 NoRoute / NoMethod 引擎级 handler：
//   - 未知路由 → 404 + resp.Fail 出口（业务码 1004 "route not found"，
//     trace_id 与 X-Request-Id 同源——审计中间件按同一 trace 回写请求头）；
//   - 方法不匹配 → 405 + Allow 头 + 业务码 1010 "method not allowed"；
//     Allow 由引擎已注册路由反查（hertz 不暴露树查询，这里按路径模式匹配
//     （:param / *catch-all 通配）收集该路径允许的方法）。
//
// 注意：NoRoute/NoMethod 链包含全部全局中间件（hertz Use 契约：中间件对
// 404/405 同样生效），因此无凭据请求仍先由 RequireAuth 出 401——
// 「先鉴权后路由」的顺序不变（未注册路径 + 无令牌 = 401，带令牌 = 404）。
package middleware

import (
	"context"
	"sort"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// NotFoundHandler 引擎级 404 出口：未知路由 → 统一 JSON 信封。
func NotFoundHandler(ctx context.Context, c *app.RequestContext) {
	resp.Fail(ctx, c, apperrors.NotFound("route not found"))
}

// MethodNotAllowedHandler 引擎级 405 出口：路由存在但方法不匹配。
// engine 用于反查该路径已注册的方法，生成 Allow 头（RFC 9110 §15.5.6）。
func MethodNotAllowedHandler(engine *server.Hertz) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if allow := allowedMethods(engine, string(c.Path())); allow != "" {
			c.Header("Allow", allow)
		}
		resp.Fail(ctx, c, apperrors.MethodNotAllowed("method not allowed"))
	}
}

// RegisterFallbackHandlers 在引擎上注册 404/405 统一出口。
// 需与 server.WithHandleMethodNotAllowed(true) 配套——缺省 hertz 把方法
// 不匹配也当 404（Issue #77 的「无 405」根因之一）。
func RegisterFallbackHandlers(h *server.Hertz) {
	h.NoRoute(NotFoundHandler)
	h.NoMethod(MethodNotAllowedHandler(h))
}

// allowedMethods 反查 path 允许的 HTTP 方法（逗号分隔，如 "GET, POST"）。
// hertz 不导出路由树查询，这里对已注册路由的路径模式做分段匹配：
// ":name" 与 "*name" 通配段命中任意请求段。无命中返回空串（不写 Allow）。
func allowedMethods(engine *server.Hertz, path string) string {
	reqSegs := splitPath(path)
	methods := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, route := range engine.Routes() {
		if !pathPatternMatch(splitPath(route.Path), reqSegs) || seen[route.Method] {
			continue
		}
		seen[route.Method] = true
		methods = append(methods, route.Method)
	}
	if len(methods) == 0 {
		return ""
	}
	sort.Strings(methods)
	return strings.Join(methods, ", ")
}

// splitPath 按 "/" 切分路径（去掉首段空串）。
func splitPath(p string) []string {
	return strings.Split(strings.Trim(p, "/"), "/")
}

// pathPatternMatch 模式段与请求段逐一比对：模式段以 ':' 或 '*' 开头即通配，
// 其余段（含根路径的空段）必须逐字相等。
func pathPatternMatch(pattern, path []string) bool {
	if len(pattern) != len(path) {
		return false
	}
	for i, seg := range pattern {
		if len(seg) > 0 && (seg[0] == ':' || seg[0] == '*') {
			continue
		}
		if seg != path[i] {
			return false
		}
	}
	return true
}
