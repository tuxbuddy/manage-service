// ai_proxy.go 控制台 AI v2 的 BFF 反向代理（/api/v2/ai/*）。
//
// 背景：ai-service 只接受 Bearer 用户 JWT，不识别控制台 HttpOnly 会话 Cookie。
// cookie 会话模式下浏览器不带 Authorization；若 nginx 仍把 /api/v2/ai/ 直连
// ai-service，所有 AI 请求都会 401 missing token。这里由 manage-service 在
// RequireAuth 之后把会话（Bearer 或 Cookie）统一转换成用户 JWT（或配置的
// AI_SERVICE_TOKEN），再把请求原样转发到 ai-service，保留流式 SSE 与上传。
package parity

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/oekit/concurrency/async"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAIProxy 注册 /api/v2/ai/* 的 BFF 代理（控制台 JWT/Cookie 鉴权后转发）。
func RegisterAIProxy(h *server.Hertz) {
	h.Any("/api/v2/ai/*path", proxyAIV2)
}

var aiV2ProxyClient = &http.Client{
	Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        32,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	},
}

// proxyAIV2 透传 ai-service 的 /api/v2/ai 请求：
//   - 请求侧：保留 method / path / query / Content-Type / Accept，注入 Bearer；
//   - 响应侧：保留状态码与关键响应头，流式拷贝响应体（SSE 逐块刷新）。
func proxyAIV2(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	var cfg conf.AIServiceConfig
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.AIService
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		resp.Fail(ctx, c, apperrors.New(apperrors.CodeServiceUnavailable,
			"ai-service is not configured (set AI_SERVICE_BASE_URL)"))
		return
	}
	target := base + string(c.Request.URI().Path())
	if q := string(c.Request.URI().QueryString()); q != "" {
		target += "?" + q
	}
	var body io.Reader
	switch string(c.Method()) {
	case http.MethodGet, http.MethodHead:
	default:
		if raw := c.Request.Body(); len(raw) > 0 {
			body = bytes.NewReader(raw)
		}
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	// 用独立 context：handler 返回后 Hertz 才开始把 SetBodyStream 写给客户端，
	// 若沿用请求 context 会被立即取消，SSE/响应体读不完。
	reqCtx, cancel := context.WithTimeout(context.Background(), timeout)
	req, err := http.NewRequestWithContext(reqCtx, string(c.Method()), target, body)
	if err != nil {
		cancel()
		resp.Fail(ctx, c, apperrors.New(apperrors.CodeInternalError, "create ai-service request failed"))
		return
	}
	if ct := string(c.Request.Header.ContentType()); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if accept := string(c.GetHeader("Accept")); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if lang := string(c.GetHeader("Accept-Language")); lang != "" {
		req.Header.Set("Accept-Language", lang)
	}
	token := cfg.Token
	if token == "" {
		token = authsvc.TokenFrom(ctx)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	upstream, err := aiV2ProxyClient.Do(req)
	if err != nil {
		cancel()
		resp.Fail(ctx, c, apperrors.New(apperrors.CodeServiceUnavailable, "call ai-service failed"))
		return
	}
	for _, name := range []string{"Content-Type", "Cache-Control", "Content-Disposition", "X-Request-Id"} {
		if v := upstream.Header.Get(name); v != "" {
			c.Response.Header.Set(name, v)
		}
	}
	if strings.Contains(upstream.Header.Get("Content-Type"), "text/event-stream") {
		c.Response.Header.Set("Cache-Control", "no-cache")
		c.Response.Header.Set("X-Accel-Buffering", "no")
	}
	c.Response.SetStatusCode(upstream.StatusCode)
	reader, writer := io.Pipe()
	c.SetBodyStream(reader, -1)
	async.GoSafeLabeled("ai-v2-proxy", func() {
		defer cancel()
		defer upstream.Body.Close()
		defer writer.Close()
		_, _ = io.Copy(writer, upstream.Body)
	})
}
