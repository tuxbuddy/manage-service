// security.go 控制台安全响应头（issue #73）。
//
// 背景：控制台把 JWT 放在 localStorage.manage_token，一旦出现 XSS 或第三方
// 脚本投毒，没有 CSP 作为第二道防线，token 可被直接外带。
//
// 策略口径（issue #73 期望 1/2）：
//   - CSP 缺省以 Content-Security-Policy-Report-Only 下发（先观察一周再切
//     SECURITY_CSP_MODE=enforce 强制；off 关闭）；
//   - script-src 'self' 不带 unsafe-inline；后端自渲染的静态文档页
//     （/api/v1/openapi/docs 内联脚本）按 sha256 哈希放行（调用方注入）；
//   - TDesign / Vue 运行时会注入 <style> 与 style 属性 → style-src 需要
//     'unsafe-inline'（issue 原文口径）；
//   - frame-ancestors 'self' 与既有 X-Frame-Options: SAMEORIGIN 同义
//     （issue 指定以 frame-ancestors 替代 X-Frame-Options，两者并存对
//     老浏览器兜底）；
//   - 另下发 X-Content-Type-Options / Referrer-Policy / Permissions-Policy；
//   - HSTS 仅在 SECURITY_HSTS_ENABLED=true 时下发（缺省关：生产由网关
//     终结 TLS 并负责 HSTS）。
package middleware

import (
	"context"
	"fmt"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
)

// CSP 模式取值（SecurityConfig.CSPMode / SECURITY_CSP_MODE）。
const (
	CSPModeReportOnly = "report-only"
	CSPModeEnforce    = "enforce"
	CSPModeOff        = "off"
)

// SecurityConfig 安全响应头装配参数（conf.Security 的中间件侧投影）。
type SecurityConfig struct {
	// Enabled 总开关：false = 不下发任何安全头。
	Enabled bool
	// CSPMode report-only（缺省）| enforce | off，见包注释。
	CSPMode string
	// HSTS 是否下发 Strict-Transport-Security。
	HSTS bool
	// ScriptHashes 额外放行的内联脚本 sha256（不带引号）：后端自渲染
	// 静态页面（openapi 文档页）用，调用方从页面 HTML 计算注入。
	ScriptHashes []string
}

// baseCSP 与前端构建解耦的通用策略（Vue SPA + TDesign 实际需要的面）。
// 逐指令说明：
//   - default-src 'self'：缺省同源；
//   - script-src 'self'：不带 unsafe-inline（XSS 第二道防线的关键）；
//   - style-src 'self' 'unsafe-inline'：TDesign/Vue 运行时注入样式与
//     style 属性（issue 原文口径）；
//   - img-src 'self' data:：图标/截图 data URI；
//   - connect-src 'self'：前端与本服务同源 API（含 SSE）；
//   - object-src 'none' / base-uri 'self' / form-action 'self'：注入面收口；
//   - frame-ancestors 'self'：与 X-Frame-Options SAMEORIGIN 同义。
const baseCSP = "default-src 'self'; base-uri 'self'; object-src 'none'; " +
	"script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self' data:; connect-src 'self'; " +
	"manifest-src 'self'; media-src 'self'; form-action 'self'; " +
	"frame-ancestors 'self'"

// permissionsPolicy 禁用摄像头/麦克风/定位（issue #73 期望 2）。
const permissionsPolicy = "camera=(), microphone=(), geolocation=()"

// NewSecurityHeaders 构造安全响应头中间件。CSPMode 非法直接报错
// （fail-loud，绝不静默按错误模式下发）。
func NewSecurityHeaders(cfg SecurityConfig) (app.HandlerFunc, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.CSPMode))
	switch mode {
	case CSPModeReportOnly, CSPModeEnforce, CSPModeOff:
	case "":
		mode = CSPModeReportOnly
	default:
		return nil, fmt.Errorf("invalid SECURITY_CSP_MODE %q (want %s|%s|%s)",
			cfg.CSPMode, CSPModeReportOnly, CSPModeEnforce, CSPModeOff)
	}
	if !cfg.Enabled {
		return func(ctx context.Context, c *app.RequestContext) { c.Next(ctx) }, nil
	}

	cspValue := buildCSP(mode, cfg.ScriptHashes)
	cspHeader := ""
	switch mode {
	case CSPModeReportOnly:
		cspHeader = "Content-Security-Policy-Report-Only"
	case CSPModeEnforce:
		cspHeader = "Content-Security-Policy"
	}

	return func(ctx context.Context, c *app.RequestContext) {
		// 先写后 Next：handler 不会覆盖这些头（除非显式改写），401/404 等
		// 错误响应同样带安全头。
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("Permissions-Policy", permissionsPolicy)
		// 与 CSP frame-ancestors 'self' 同义，老浏览器兜底。
		c.Header("X-Frame-Options", "SAMEORIGIN")
		if cspHeader != "" {
			c.Header(cspHeader, cspValue)
		}
		if cfg.HSTS {
			c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		c.Next(ctx)
	}, nil
}

// buildCSP 按模式拼装 CSP 值；off 返回空串。
func buildCSP(mode string, scriptHashes []string) string {
	if mode == CSPModeOff {
		return ""
	}
	value := baseCSP
	if len(scriptHashes) > 0 {
		tokens := make([]string, 0, len(scriptHashes))
		for _, h := range scriptHashes {
			h = strings.TrimSpace(h)
			if h == "" {
				continue
			}
			tokens = append(tokens, "'"+h+"'")
		}
		if len(tokens) > 0 {
			// 替换 script-src 'self' 段：追加哈希 token。
			value = strings.Replace(value, "script-src 'self'",
				"script-src 'self' "+strings.Join(tokens, " "), 1)
		}
	}
	return value
}
