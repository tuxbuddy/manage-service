// cors_test.go issue #28：CORS 按配置装配的三态行为（允许域 / 拒绝域 /
// 无 Origin 头）+ 空配置缺省关闭与既有行为逐字节一致。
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

const (
	corsTestOrigin    = "https://console.example.com"
	corsForeignOrigin = "https://evil.example.com"
	corsTestPath      = "/cors-test"
)

// newCORSEngine 构造带固定响应的测试引擎；handler 为 nil 时不装 CORS 中间件。
func newCORSEngine(t *testing.T, handler app.HandlerFunc) *server.Hertz {
	t.Helper()
	h := server.New()
	if handler != nil {
		h.Use(handler)
	}
	echo := func(ctx context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "ok")
	}
	h.GET(corsTestPath, echo)
	h.POST(corsTestPath, echo)
	return h
}

// TestNewCORSDefaultOff 空白名单 = 不装配中间件（跨域明确拒绝，判据 1）；
// 生产模式必须给出显式告警（判据 3），非生产保持安静。
func TestNewCORSDefaultOff(t *testing.T) {
	handler, report, err := NewCORS(CORSConfig{})
	if err != nil {
		t.Fatalf("NewCORS(empty) error: %v", err)
	}
	if handler != nil {
		t.Fatal("empty allow list must not install CORS middleware (handler must be nil)")
	}
	if report.Enabled || report.Wildcard {
		t.Fatalf("report = %+v, want zero value", report)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("debug mode warnings = %v, want none", report.Warnings)
	}

	_, releaseReport, err := NewCORS(CORSConfig{Release: true})
	if err != nil {
		t.Fatalf("NewCORS(empty, release) error: %v", err)
	}
	if len(releaseReport.Warnings) != 1 ||
		!strings.Contains(releaseReport.Warnings[0], "CORS_ALLOW_ORIGINS is empty") {
		t.Fatalf("release warnings = %v, want explicit empty-config warning", releaseReport.Warnings)
	}
}

// TestNewCORSWildcardWarnsInRelease 通配 * = 放行任意 Origin，生产模式必须告警。
func TestNewCORSWildcardWarnsInRelease(t *testing.T) {
	handler, report, err := NewCORS(CORSConfig{AllowOrigins: []string{"*"}, Release: true})
	if err != nil {
		t.Fatalf("NewCORS(*) error: %v", err)
	}
	if handler == nil || !report.Enabled || !report.Wildcard {
		t.Fatalf("handler=%v report=%+v, want enabled wildcard", handler != nil, report)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], `"*"`) {
		t.Fatalf("release wildcard warnings = %v, want open-CORS warning", report.Warnings)
	}

	// 非生产不打扰。
	if _, debugReport, err := NewCORS(CORSConfig{AllowOrigins: []string{"*"}}); err != nil ||
		len(debugReport.Warnings) != 0 {
		t.Fatalf("debug wildcard report=%+v err=%v, want no warnings", debugReport, err)
	}
}

// TestNewCORSRejectsMalformedOrigin 缺 scheme 的白名单条目 fail-fast，
// 不进入 hertz-contrib 的 panic 路径。
func TestNewCORSRejectsMalformedOrigin(t *testing.T) {
	if _, _, err := NewCORS(CORSConfig{AllowOrigins: []string{"console.example.com"}}); err == nil {
		t.Fatal("origin without scheme must be rejected with error")
	}
}

// TestCORSConfiguredOrigins 按配置渲染：允许域通过、拒绝域 403、预检与
// 实际请求同一份策略（判据 2）、无 Origin 头不产生任何 CORS 头（判据 4）。
func TestCORSConfiguredOrigins(t *testing.T) {
	handler, report, err := NewCORS(CORSConfig{AllowOrigins: []string{corsTestOrigin}})
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}
	if !report.Enabled || report.Wildcard {
		t.Fatalf("report = %+v, want enabled non-wildcard", report)
	}
	h := newCORSEngine(t, handler)

	// 允许域：通过并按配置渲染 ACAO。
	rec := ut.PerformRequest(h.Engine, "GET", corsTestPath, nil,
		ut.Header{Key: "Origin", Value: corsTestOrigin})
	if rec.Code != consts.StatusOK {
		t.Fatalf("allowed origin status = %d, want 200", rec.Code)
	}
	if got := rec.Result().Header.Get("Access-Control-Allow-Origin"); got != corsTestOrigin {
		t.Fatalf("ACAO = %q, want %q", got, corsTestOrigin)
	}
	if got := rec.Result().Header.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Fatalf("Vary = %q, want Origin", got)
	}

	// 拒绝域：hertz-contrib 拒绝（403）且不渲染任何 ACAO。
	rec = ut.PerformRequest(h.Engine, "GET", corsTestPath, nil,
		ut.Header{Key: "Origin", Value: corsForeignOrigin})
	if rec.Code != consts.StatusForbidden {
		t.Fatalf("foreign origin status = %d, want 403", rec.Code)
	}
	if got := rec.Result().Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("foreign origin ACAO = %q, want empty", got)
	}

	// 无 Origin 头：正常响应，零 CORS 头（判据 4 第三种）。
	rec = ut.PerformRequest(h.Engine, "GET", corsTestPath, nil)
	if rec.Code != consts.StatusOK || string(rec.Body.Bytes()) != "ok" {
		t.Fatalf("no-origin response = %d %q, want 200 ok", rec.Code, rec.Body.String())
	}
	for _, key := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers", "Access-Control-Allow-Credentials"} {
		if got := rec.Result().Header.Get(key); got != "" {
			t.Fatalf("no-origin %s = %q, want empty", key, got)
		}
	}

	// 预检（允许域）：204 + 与实际请求同一份白名单渲染的方法/头。
	rec = ut.PerformRequest(h.Engine, "OPTIONS", corsTestPath, nil,
		ut.Header{Key: "Origin", Value: corsTestOrigin},
		ut.Header{Key: "Access-Control-Request-Method", Value: "POST"},
		ut.Header{Key: "Access-Control-Request-Headers", Value: "x-csrf-token"})
	if rec.Code != consts.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Result().Header.Get("Access-Control-Allow-Origin"); got != corsTestOrigin {
		t.Fatalf("preflight ACAO = %q, want %q", got, corsTestOrigin)
	}
	if got := rec.Result().Header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, "POST") {
		t.Fatalf("preflight ACAM = %q, want POST", got)
	}
	// 预检头的字段名由库归一化为 canonical form（X-Csrf-Token），按值比对。
	if got := strings.ToLower(rec.Result().Header.Get("Access-Control-Allow-Headers")); !strings.Contains(got, "x-csrf-token") {
		t.Fatalf("preflight ACAH = %q, want X-CSRF-Token", got)
	}
	if got := rec.Result().Header.Get("Access-Control-Max-Age"); got == "" {
		t.Fatal("preflight Max-Age missing")
	}

	// 预检（拒绝域）：同样拒绝，预检与实际请求策略一致。
	rec = ut.PerformRequest(h.Engine, "OPTIONS", corsTestPath, nil,
		ut.Header{Key: "Origin", Value: corsForeignOrigin},
		ut.Header{Key: "Access-Control-Request-Method", Value: "POST"})
	if rec.Code != consts.StatusForbidden {
		t.Fatalf("foreign preflight status = %d, want 403", rec.Code)
	}
	if got := rec.Result().Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("foreign preflight ACAO = %q, want empty", got)
	}
}

// TestCORSDefaultOffByteIdentical 空配置装配结果与「从未有 CORS 中间件」的
// 基线逐字节一致：即使请求带 Origin 也不得出现任何 Access-Control-* 头
// （守住「不再静默回落 *」的回归，判据 1 / 4）。
func TestCORSDefaultOffByteIdentical(t *testing.T) {
	baseline := newCORSEngine(t, nil)

	handler, _, err := NewCORS(CORSConfig{})
	if err != nil {
		t.Fatalf("NewCORS(empty): %v", err)
	}
	if handler != nil {
		t.Fatal("empty config must produce nil handler")
	}
	off := newCORSEngine(t, handler)

	requests := []struct {
		name    string
		method  string
		headers []ut.Header
	}{
		{"no-origin", "GET", nil},
		{"origin-present", "GET", []ut.Header{{Key: "Origin", Value: corsTestOrigin}}},
		{"foreign-origin", "GET", []ut.Header{{Key: "Origin", Value: corsForeignOrigin}}},
		{"preflight", "OPTIONS", []ut.Header{
			{Key: "Origin", Value: corsTestOrigin},
			{Key: "Access-Control-Request-Method", Value: "POST"},
		}},
	}
	for _, tc := range requests {
		want := ut.PerformRequest(baseline.Engine, tc.method, corsTestPath, nil, tc.headers...)
		got := ut.PerformRequest(off.Engine, tc.method, corsTestPath, nil, tc.headers...)
		if want.Code != got.Code {
			t.Fatalf("%s status = %d, baseline %d", tc.name, got.Code, want.Code)
		}
		if want.Body.String() != got.Body.String() {
			t.Fatalf("%s body = %q, baseline %q", tc.name, got.Body.String(), want.Body.String())
		}
		wantHeaders := headerMap(&want.Result().Header)
		gotHeaders := headerMap(&got.Result().Header)
		if len(wantHeaders) != len(gotHeaders) {
			t.Fatalf("%s headers = %v, baseline %v", tc.name, gotHeaders, wantHeaders)
		}
		for key, value := range wantHeaders {
			if gotHeaders[key] != value {
				t.Fatalf("%s header %s = %q, baseline %q", tc.name, key, gotHeaders[key], value)
			}
		}
		// 显式兜底：缺省关闭时任何请求都不得携带 CORS 头。
		for _, key := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods",
			"Access-Control-Allow-Headers", "Access-Control-Allow-Credentials",
			"Access-Control-Expose-Headers"} {
			if got.Result().Header.Get(key) != "" {
				t.Fatalf("%s default-off leaked %s = %q", tc.name, key, got.Result().Header.Get(key))
			}
		}
	}
}

// headerMap 汇总响应头为单值 map（VisitAll 按 key 去重取首值）。
func headerMap(h interface{ VisitAll(func(key, value []byte)) }) map[string]string {
	out := map[string]string{}
	h.VisitAll(func(key, value []byte) {
		out[string(key)] = string(value)
	})
	return out
}
