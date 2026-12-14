// auth_lockout_flow_test.go issue #71：登录分层节流的 HTTP 面全链路——
// 429 中文提示 + Retry-After 响应头 + 闸门期内正确密码 429、跨闸门后 200。
// 走真实 gen 登录 handler（外部测试包 middleware_test，避免 import cycle）。
package middleware_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/test/assert"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	genauth "github.com/tuxbuddy/manage-service/gen/http/handler/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// TestLoginLockoutFlowRetryAfterAndChinese 覆盖 issue #71 判据 3/5 的 HTTP 语义：
//   - 第 1 次失败：401 中文提示，尚无 Retry-After；
//   - 紧接着的尝试（含正确密码）：429 + Retry-After + 中文「登录失败次数过多…」；
//   - 等待 Retry-After 后正确密码登录成功（闸门短、可见、可自愈——旧实现
//     这里是 15 分钟硬锁且正确密码也被拒）。
func TestLoginLockoutFlowRetryAfterAndChinese(t *testing.T) {
	// 阈值 4 贴近 issue 环境；真实时钟下连续尝试天然落在闸门内。
	auth := newFlowTestEnvWithAuth(t, conf.AuthConfig{
		JWTSecret:             "lockout-flow-secret",
		TokenTTLHours:         1,
		AdminInitialPassword:  "admin-test-pass",
		LoginLockoutThreshold: 4,
	})

	h := server.New()
	h.Use(authmw.RequireAuth(auth, func(c *app.RequestContext) bool {
		return string(c.Path()) == "/api/v1/auth/login"
	}))
	h.POST("/api/v1/auth/login", genauth.Login)

	login := func(password string) *ut.ResponseRecorder {
		t.Helper()
		body := `{"username":"admin","password":"` + password + `"}`
		return ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login",
			&ut.Body{Body: strings.NewReader(body), Len: len(body)},
			ut.Header{Key: "Content-Type", Value: "application/json"})
	}

	// 第 1 次失败：401 中文，未进闸门所以没有 Retry-After。
	rec := login("wrong")
	assert.DeepEqual(t, consts.StatusUnauthorized, rec.Code)
	if !strings.Contains(rec.Body.String(), "用户名或密码错误") {
		t.Fatalf("401 body = %s, want 中文提示", rec.Body.String())
	}
	if got := string(rec.Result().Header.Peek("Retry-After")); got != "" {
		t.Fatalf("401 Retry-After = %q, want empty", got)
	}

	// 立即的第 2 次尝试：1 秒递增延迟闸门 → 429 + Retry-After:1 + 中文。
	rec = login("wrong")
	assert.DeepEqual(t, consts.StatusTooManyRequests, rec.Code)
	if !strings.Contains(rec.Body.String(), `"code":1008`) ||
		!strings.Contains(rec.Body.String(), "登录失败次数过多") ||
		!strings.Contains(rec.Body.String(), "秒后再试") {
		t.Fatalf("429 body = %s, want 1008 + 中文提示", rec.Body.String())
	}
	if got := string(rec.Result().Header.Peek("Retry-After")); got != "1" {
		t.Fatalf("429 Retry-After = %q, want 1", got)
	}

	// 闸门期内的正确密码同样先吃 429 + Retry-After（issue 判据 5 分支 A）；
	// 极快机器上闸门也可能已过 → 直接 200（分支 B，issue 同样允许）。
	rec = login("admin-test-pass")
	switch rec.Code {
	case consts.StatusTooManyRequests:
		ra := string(rec.Result().Header.Peek("Retry-After"))
		if ra == "" {
			t.Fatalf("gated 429 body = %s, want Retry-After", rec.Body.String())
		}
		secs, err := strconv.Atoi(ra)
		if err != nil || secs < 1 {
			t.Fatalf("Retry-After = %q, want 正整数秒", ra)
		}
		// 等待 Retry-After 后正确密码必须能登录成功（可自愈，不是 15 分钟硬锁）。
		time.Sleep(time.Duration(secs)*time.Second + 100*time.Millisecond)
	case consts.StatusOK:
		// 闸门已过：正确密码直接成功。
	default:
		t.Fatalf("gated correct login code = %d, want 200 或 429", rec.Code)
	}
	rec = login("admin-test-pass")
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
}
