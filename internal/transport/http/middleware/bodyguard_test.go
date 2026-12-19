package middleware

import (
	"context"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
)

// TestBodySizeGuard issue #102：Content-Length 超限提前 413；分块传输
// （无 Content-Length）与豁免路由放行；limit≤0 = 关闭。
func TestBodySizeGuard(t *testing.T) {
	const limit = 32 << 20
	exempt := func(method, path string) bool { return path == "/api/v1/artifacts" }

	run := func(path string, contentLength int, setHeader bool) int {
		rctx := ut.CreateUtRequestContext("POST", path, nil)
		if setHeader {
			rctx.Request.Header.SetContentLength(contentLength)
		}
		h := BodySizeGuard(limit, exempt)
		h(context.Background(), rctx)
		return rctx.Response.StatusCode()
	}

	// 超限（声明 Content-Length）：413 提前拒绝。
	if code := run("/api/v1/agents/register", int(limit)+1, true); code != 413 {
		t.Fatalf("over-limit request: status = %d, want 413", code)
	}
	// 限内：放行（后续 handler 返回 404 由路由决定，这里只断言中间件不拦）。
	if code := run("/api/v1/agents/register", 1024, true); code == 413 {
		t.Fatal("within-limit request must not be rejected")
	}
	// 分块传输（无 Content-Length）：不判，放行。
	if code := run("/api/v1/agents/register", 0, false); code == 413 {
		t.Fatal("chunked request must not be judged by Content-Length guard")
	}
	// 豁免路由：即使超限也放行（大体积上传面）。
	if code := run("/api/v1/artifacts", int(limit)+1, true); code == 413 {
		t.Fatal("exempt route must not be rejected")
	}
	// 关闭（limit=0）：恒放行。
	rctx := ut.CreateUtRequestContext("POST", "/x", nil)
	rctx.Request.Header.SetContentLength(1 << 30)
	BodySizeGuard(0, exempt)(context.Background(), rctx)
	if rctx.Response.StatusCode() == 413 {
		t.Fatal("disabled guard must not reject")
	}
}
