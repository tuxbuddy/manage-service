package middleware

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/ut"
)

func TestIsAgentEndpoint(t *testing.T) {
	cases := []struct {
		method string
		path   string
		want   bool
	}{
		{"POST", "/api/v1/agents/register", true},
		{"POST", "/api/v1/agents/42/heartbeat", true},
		{"GET", "/api/v1/agents/42/repository-configs", true},
		{"POST", "/api/v1/agents/42/repository-configs/7/ack", true},
		{"GET", "/api/v1/agents/42/command-tasks", true},
		{"POST", "/api/v1/agents/42/command-tasks/7/result", true},
		{"GET", "/api/v1/agents/42/ops-tasks", true},
		{"POST", "/api/v1/agents/42/ops-tasks/7/result", true},
		{"POST", "/api/v1/agents/42/inventory", true},
		{"GET", "/api/v1/agents/42/inventory", false},
		{"POST", "/api/v1/agents/42/metrics", true},
		{"GET", "/api/v1/agents/42/metrics/latest", false},
		// 进程级 Top-K 快照上报（manage-service#54）：POST 属 agent 面。
		{"POST", "/api/v1/agents/42/topk", true},
		{"GET", "/api/v1/agents/42/topk", false},
		{"GET", "/api/v1/agents/42/artifacts/7/download", true},
		{"GET", "/api/v1/agents", false},
		{"GET", "/api/v1/agents/42", false},
		{"PATCH", "/api/v1/agents/42/status", false},
		{"POST", "/api/v1/agents/42/self-update-events", true},
		{"GET", "/api/v1/agents/42/self-update-events", false},
		{"POST", "/api/v1/agents/register/extra", false},
		{"GET", "/api/v1/projects/1/repositories", false},
		// 自助升级（manage-agent#38 M4）：清单与事件上报属 agent 面，
		// 控制台查询（GET 事件 / 状态）不属。
		{"GET", "/api/v1/agent-releases/manifest", true},
		// POST 是控制台发布面（JWT），不属 agent 接入面——判 true 会让
		// RequireAuth skip 兜底跳过 JWT 注入（M5 实测 401 login required）。
		{"POST", "/api/v1/agent-releases/manifest", false},
		{"POST", "/api/v1/agents/42/self-update-events", true},
		{"GET", "/api/v1/agents/42/self-update-events", false},
		{"GET", "/api/v1/agent-releases/status", false},
	}
	for _, tc := range cases {
		if got := IsAgentEndpoint(tc.method, tc.path); got != tc.want {
			t.Fatalf("IsAgentEndpoint(%q, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

// 清单拉取是公开只读面：即使配了共享令牌（生产常态），GET 清单也必须放行，
// 否则 agent 永远拉不到清单（回归：曾返回 401 invalid agent token）。
func TestRequireAgentAuthManifestPublicWithSharedToken(t *testing.T) {
	handler := RequireAgentAuth(nil, "shared-secret", false)
	rctx := ut.CreateUtRequestContext("GET", releaseManifestPath, nil)
	handler(context.Background(), rctx)
	if rctx.Response.StatusCode() != 200 {
		t.Fatalf("manifest with shared token configured: status = %d, want 200 (public read)",
			rctx.Response.StatusCode())
	}
	if body := string(rctx.Response.Body()); strings.Contains(body, "invalid agent token") {
		t.Fatalf("manifest rejected: %s", body)
	}
}

func TestValidAgentToken(t *testing.T) {
	if !validAgentToken("secret", "secret") {
		t.Fatal("matching token rejected")
	}
	if validAgentToken("secret", "") || validAgentToken("secret", "secreT") {
		t.Fatal("invalid token accepted")
	}
}

func TestAgentIDFromPath(t *testing.T) {
	cases := map[string]struct {
		id uint64
		ok bool
	}{
		"/api/v1/agents/42/heartbeat":                {42, true},
		"/api/v1/agents/42/repository-configs":       {42, true},
		"/api/v1/agents/42/repository-configs/7/ack": {42, true},
		"/api/v1/agents/register":                    {0, false},
		"/api/v1/agents/0/heartbeat":                 {0, false},
		"/api/v1/agents/abc/heartbeat":               {0, false},
		"/api/v1/projects/1/repositories":            {0, false},
	}
	for path, want := range cases {
		id, ok := AgentIDFromPath(path)
		if id != want.id || ok != want.ok {
			t.Fatalf("AgentIDFromPath(%q) = %d,%v want %d,%v", path, id, ok, want.id, want.ok)
		}
	}
}

// callRegister 构造一次注册请求并执行中间件，返回响应上下文（断言状态码/文案）。
func callRegister(t *testing.T, handler app.HandlerFunc, headers map[string]string) *app.RequestContext {
	t.Helper()
	var hdrs []ut.Header
	for k, v := range headers {
		hdrs = append(hdrs, ut.Header{Key: k, Value: v})
	}
	rctx := ut.CreateUtRequestContext("POST", "/api/v1/agents/register", nil, hdrs...)
	handler(context.Background(), rctx)
	return rctx
}

func resetSharedRegisterLimiters() {
	sharedRegisterLimiters.Range(func(key, _ any) bool {
		sharedRegisterLimiters.Delete(key)
		return true
	})
}

// 注册边界（issue #2）：仅一次性令牌模式下，共享令牌（含放进 X-Register-Token
// 的兼容写法）必须被拒绝；一次性令牌放行给业务层；无令牌拒绝。
func TestRequireAgentAuthRegisterOnetimeOnly(t *testing.T) {
	handler := RequireAgentAuth(nil, "shared-secret", true)

	if r := callRegister(t, handler, map[string]string{AgentTokenHeader: "shared-secret"}); r.Response.StatusCode() != 403 {
		t.Fatalf("shared token via X-Agent-Token: status = %d, want 403", r.Response.StatusCode())
	} else if !strings.Contains(string(r.Response.Body()), "shared register token is disabled") {
		t.Fatalf("unexpected message: %s", r.Response.Body())
	}
	if r := callRegister(t, handler, map[string]string{RegisterTokenHeader: "shared-secret"}); r.Response.StatusCode() != 403 {
		t.Fatalf("shared token via X-Register-Token: status = %d, want 403", r.Response.StatusCode())
	}
	// 一次性令牌（mrt_ 前缀）由业务层校验，中间件放行。
	if r := callRegister(t, handler, map[string]string{RegisterTokenHeader: "mrt_once-only-token"}); r.Response.StatusCode() != 200 {
		t.Fatalf("one-time token: status = %d, want 200 (delegated)", r.Response.StatusCode())
	}
	if r := callRegister(t, handler, nil); r.Response.StatusCode() != 401 {
		t.Fatalf("no token: status = %d, want 401", r.Response.StatusCode())
	}
}

// 共享令牌路径显式放开时：仍接受共享令牌注册，但按来源 IP 限流（第 6 次起 429）。
func TestRequireAgentAuthRegisterSharedPathRateLimited(t *testing.T) {
	resetSharedRegisterLimiters()
	handler := RequireAgentAuth(nil, "shared-secret", false)

	for i := 0; i < sharedRegisterBurst; i++ {
		if r := callRegister(t, handler, map[string]string{AgentTokenHeader: "shared-secret"}); r.Response.StatusCode() != 200 {
			t.Fatalf("attempt %d: status = %d, want 200", i+1, r.Response.StatusCode())
		}
	}
	if r := callRegister(t, handler, map[string]string{AgentTokenHeader: "shared-secret"}); r.Response.StatusCode() != 429 {
		t.Fatalf("over-limit attempt: status = %d, want 429", r.Response.StatusCode())
	}
	// 一次性令牌路径不受共享路径限流影响。
	if r := callRegister(t, handler, map[string]string{RegisterTokenHeader: "mrt_once-only-token"}); r.Response.StatusCode() != 200 {
		t.Fatalf("one-time token after rate limit: status = %d, want 200", r.Response.StatusCode())
	}
	// 无令牌仍然拒绝。
	if r := callRegister(t, handler, nil); r.Response.StatusCode() != 401 {
		t.Fatalf("no token: status = %d, want 401", r.Response.StatusCode())
	}
}

// 未配置共享令牌且未开启 onetimeOnly 的开发模式保持旧行为：开放注册。
func TestRequireAgentAuthRegisterOpenModeUnchanged(t *testing.T) {
	handler := RequireAgentAuth(nil, "", false)
	if r := callRegister(t, handler, nil); r.Response.StatusCode() != 200 {
		t.Fatalf("open mode no token: status = %d, want 200", r.Response.StatusCode())
	}
}

// 存量 agent 兼容：心跳等非注册端点仍接受共享令牌（两种模式一致）。
func TestRequireAgentAuthAgentEndpointsAcceptSharedToken(t *testing.T) {
	for _, onetimeOnly := range []bool{true, false} {
		handler := RequireAgentAuth(nil, "shared-secret", onetimeOnly)
		rctx := ut.CreateUtRequestContext("POST", "/api/v1/agents/42/heartbeat", nil,
			ut.Header{Key: AgentTokenHeader, Value: "shared-secret"})
		handler(context.Background(), rctx)
		if rctx.Response.StatusCode() != 200 {
			t.Fatalf("onetimeOnly=%v heartbeat with shared token: status = %d, want 200",
				onetimeOnly, rctx.Response.StatusCode())
		}
	}
}
