// security_test.go issue #73：安全响应头的三态（report-only 缺省 / enforce /
// off）+ 标准头存在性 + 文档页内联脚本哈希放行 + TDesign 样式面冒烟。
package middleware

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// newSecurityEngine 装配安全头中间件 + 一个 200 路由 + 404 兜底。
func newSecurityEngine(t *testing.T, cfg SecurityConfig) *server.Hertz {
	t.Helper()
	handler, err := NewSecurityHeaders(cfg)
	if err != nil {
		t.Fatalf("NewSecurityHeaders(%+v): %v", cfg, err)
	}
	h := server.New(server.WithHandleMethodNotAllowed(true))
	h.Use(handler)
	h.GET("/sec-test", func(ctx context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "ok")
	})
	RegisterFallbackHandlers(h)
	return h
}

// cspDirective 从 CSP 值里取单条指令（按 "; " 切分）。
func cspDirective(t *testing.T, value, name string) string {
	t.Helper()
	for _, part := range strings.Split(value, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, name+" ") || part == name {
			return part
		}
	}
	return ""
}

// TestSecurityHeadersReportOnlyDefault 缺省 = Report-Only 上线观察
// （issue #73 期望 1：先 Report-Only 一周再强制）+ 标准头齐全。
func TestSecurityHeadersReportOnlyDefault(t *testing.T) {
	h := newSecurityEngine(t, SecurityConfig{
		Enabled: true, CSPMode: CSPModeReportOnly,
		ScriptHashes: []string{"sha256-abc123"},
	})
	w := ut.PerformRequest(h.Engine, "GET", "/sec-test", nil)

	if got := string(w.Result().Header.Peek("Content-Security-Policy")); got != "" {
		t.Fatalf("report-only 模式不得下发强制 CSP，got %q", got)
	}
	report := string(w.Result().Header.Peek("Content-Security-Policy-Report-Only"))
	if report == "" {
		t.Fatal("缺少 Content-Security-Policy-Report-Only")
	}
	if !strings.Contains(report, "default-src 'self'") {
		t.Fatalf("CSP 缺 default-src 'self': %s", report)
	}

	// script-src 必须 'self' 且不带 unsafe-inline（XSS 第二道防线），
	// 文档页内联脚本按注入的 sha256 放行。
	scriptSrc := cspDirective(t, report, "script-src")
	if scriptSrc != "script-src 'self' 'sha256-abc123'" {
		t.Fatalf("script-src = %q, want %q", scriptSrc, "script-src 'self' 'sha256-abc123'")
	}
	if strings.Contains(scriptSrc, "unsafe-inline") {
		t.Fatalf("script-src 不得含 unsafe-inline: %s", scriptSrc)
	}

	// 样式面冒烟：TDesign/Vue 运行时注入样式 → style-src 需要 unsafe-inline。
	styleSrc := cspDirective(t, report, "style-src")
	if !strings.Contains(styleSrc, "'unsafe-inline'") {
		t.Fatalf("style-src 需放行 'unsafe-inline'（TDesign 内联样式），got %q", styleSrc)
	}
	if cspDirective(t, report, "frame-ancestors") != "frame-ancestors 'self'" {
		t.Fatalf("frame-ancestors 应为 'self': %s", report)
	}
	if !strings.Contains(report, "img-src 'self' data:") {
		t.Fatalf("img-src 缺 data:: %s", report)
	}
	if !strings.Contains(report, "connect-src 'self'") {
		t.Fatalf("connect-src 缺 'self': %s", report)
	}

	// 其余标准头（issue #73 实测表期望补齐/对齐）。
	if got := string(w.Result().Header.Peek("X-Content-Type-Options")); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := string(w.Result().Header.Peek("Referrer-Policy")); got != "strict-origin-when-cross-origin" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
	pp := string(w.Result().Header.Peek("Permissions-Policy"))
	for _, want := range []string{"camera=()", "microphone=()", "geolocation=()"} {
		if !strings.Contains(pp, want) {
			t.Fatalf("Permissions-Policy 缺 %s: %q", want, pp)
		}
	}
	if got := string(w.Result().Header.Peek("X-Frame-Options")); got != "SAMEORIGIN" {
		t.Fatalf("X-Frame-Options = %q", got)
	}
	if got := string(w.Result().Header.Peek("Strict-Transport-Security")); got != "" {
		t.Fatalf("HSTS 缺省不应下发, got %q", got)
	}
}

// TestSecurityHeadersEnforceAndOff enforce / off 两态 + HSTS 开关。
func TestSecurityHeadersEnforceAndOff(t *testing.T) {
	// enforce：强制头下发、Report-Only 不下发。
	h := newSecurityEngine(t, SecurityConfig{Enabled: true, CSPMode: CSPModeEnforce, HSTS: true})
	w := ut.PerformRequest(h.Engine, "GET", "/sec-test", nil)
	if got := string(w.Result().Header.Peek("Content-Security-Policy")); got == "" {
		t.Fatal("enforce 模式缺少 Content-Security-Policy")
	}
	if got := string(w.Result().Header.Peek("Content-Security-Policy-Report-Only")); got != "" {
		t.Fatalf("enforce 模式不应再发 Report-Only: %q", got)
	}
	if got := string(w.Result().Header.Peek("Strict-Transport-Security")); !strings.Contains(got, "max-age=") {
		t.Fatalf("HSTS 开启时应下发, got %q", got)
	}

	// off：CSP 两头都不发，其余标准头保留。
	h = newSecurityEngine(t, SecurityConfig{Enabled: true, CSPMode: CSPModeOff})
	w = ut.PerformRequest(h.Engine, "GET", "/sec-test", nil)
	if got := string(w.Result().Header.Peek("Content-Security-Policy")); got != "" {
		t.Fatalf("off 模式不应下发 CSP: %q", got)
	}
	if got := string(w.Result().Header.Peek("Content-Security-Policy-Report-Only")); got != "" {
		t.Fatalf("off 模式不应下发 Report-Only: %q", got)
	}
	if got := string(w.Result().Header.Peek("X-Content-Type-Options")); got != "nosniff" {
		t.Fatalf("off 模式标准头应保留, got %q", got)
	}

	// 总开关关闭：一个安全头都不发。
	h = newSecurityEngine(t, SecurityConfig{Enabled: false, CSPMode: CSPModeReportOnly})
	w = ut.PerformRequest(h.Engine, "GET", "/sec-test", nil)
	for _, hdr := range []string{
		"Content-Security-Policy", "Content-Security-Policy-Report-Only",
		"X-Content-Type-Options", "Referrer-Policy", "Permissions-Policy",
	} {
		if got := string(w.Result().Header.Peek(hdr)); got != "" {
			t.Fatalf("Enabled=false 不应下发 %s: %q", hdr, got)
		}
	}
}

// TestSecurityHeadersInvalidMode 非法 CSP 模式 fail-loud。
func TestSecurityHeadersInvalidMode(t *testing.T) {
	if _, err := NewSecurityHeaders(SecurityConfig{Enabled: true, CSPMode: "reportonly"}); err == nil {
		t.Fatal("非法 CSPMode 必须报错")
	}
}

// TestSecurityHeadersOnErrorResponses 404 兜底响应同样带安全头
// （错误路径不漏配）。
func TestSecurityHeadersOnErrorResponses(t *testing.T) {
	h := newSecurityEngine(t, SecurityConfig{Enabled: true, CSPMode: CSPModeReportOnly})
	w := ut.PerformRequest(h.Engine, "GET", "/definitely-missing", nil)
	if w.Result().StatusCode() != consts.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Result().StatusCode())
	}
	if got := string(w.Result().Header.Peek("Content-Security-Policy-Report-Only")); got == "" {
		t.Fatal("404 响应缺少 CSP-Report-Only")
	}
	if got := string(w.Result().Header.Peek("X-Content-Type-Options")); got != "nosniff" {
		t.Fatalf("404 响应缺少 nosniff: %q", got)
	}
}
