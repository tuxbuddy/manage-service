// agent_rate_limit_test.go issue #34：agent 接入端点按 agent 维度限流——
// 突发放行 / 超速 429 / 时间回填 / 不同计量键互相隔离。
package middleware

import (
	"context"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
)

// resetAgentEndpointLimiters 清空接入端点限流器（测试隔离：包级限流器
// 表在整个测试进程内存活，与 resetSharedRegisterLimiters 同因）。
func resetAgentEndpointLimiters() {
	resetAgentEndpointLimitersForTest()
	resetTerminalEndpointLimitersForTest()
}

// TestAllowAgentEndpointBurstAndIsolation 突发额度内放行、超出拒绝，
// 且不同 agent_id 的额度互相独立（一只节点刷量不影响其它节点）。
func TestAllowAgentEndpointBurstAndIsolation(t *testing.T) {
	resetAgentEndpointLimiters()
	key := "agent:990101"
	for i := 0; i < agentEndpointBurst; i++ {
		if !allowAgentEndpoint(key) {
			t.Fatalf("request %d within burst must pass", i+1)
		}
	}
	if allowAgentEndpoint(key) {
		t.Fatalf("request %d over burst must be rejected", agentEndpointBurst+1)
	}
	// 隔离：另一只节点的额度不受影响。
	if !allowAgentEndpoint("agent:990102") {
		t.Fatal("other agent key must have its own quota")
	}
}

// TestAgentEndpointRateLimitRefills 限流不是永久拒绝：经过一个间隔后额度回填。
func TestAgentEndpointRateLimitRefills(t *testing.T) {
	resetAgentEndpointLimiters()
	key := "ip:198.51.100.7"
	for i := 0; i < agentEndpointBurst; i++ {
		if !allowAgentEndpoint(key) {
			t.Fatalf("request %d within burst must pass", i+1)
		}
	}
	if allowAgentEndpoint(key) {
		t.Fatal("over-burst request must be rejected")
	}
	time.Sleep(agentEndpointInterval + 60*time.Millisecond)
	if !allowAgentEndpoint(key) {
		t.Fatal("quota must refill after one interval")
	}
}

// TestRequireAgentAuthEndpointRateLimited 端到端：共享令牌心跳按路径
// agent_id 计量，突发 20 次 200、第 21 次 429（判据「按 agent 限流」）。
func TestRequireAgentAuthEndpointRateLimited(t *testing.T) {
	resetAgentEndpointLimiters()
	handler := RequireAgentAuth(nil, "shared-secret", false)
	heartbeat := func() int {
		rctx := ut.CreateUtRequestContext("POST", "/api/v1/agents/990103/heartbeat", nil,
			ut.Header{Key: AgentTokenHeader, Value: "shared-secret"})
		handler(context.Background(), rctx)
		return rctx.Response.StatusCode()
	}
	for i := 0; i < agentEndpointBurst; i++ {
		if code := heartbeat(); code != 200 {
			t.Fatalf("heartbeat %d: status = %d, want 200", i+1, code)
		}
	}
	if code := heartbeat(); code != 429 {
		t.Fatalf("over-limit heartbeat: status = %d, want 429", code)
	}
	// 其它节点不受影响（按 agent 计量，不按来源 IP 一刀切）。
	rctx := ut.CreateUtRequestContext("POST", "/api/v1/agents/990104/heartbeat", nil,
		ut.Header{Key: AgentTokenHeader, Value: "shared-secret"})
	handler(context.Background(), rctx)
	if code := rctx.Response.StatusCode(); code != 200 {
		t.Fatalf("other agent heartbeat: status = %d, want 200", code)
	}
}

// TestTerminalEndpointRateLimitSplit issue #95：终端端点走独立桶——同一
// agent 把通用桶刷满后，terminal-work 仍放行（反之亦然），终端轮询不再
// 挤占心跳/指标的额度。
func TestTerminalEndpointRateLimitSplit(t *testing.T) {
	resetAgentEndpointLimiters()
	key := "agent:990105"
	for i := 0; i < agentEndpointBurst; i++ {
		if !allowAgentEndpointRate("/api/v1/agents/990105/heartbeat", key) {
			t.Fatalf("heartbeat %d within burst must pass", i+1)
		}
	}
	if allowAgentEndpointRate("/api/v1/agents/990105/heartbeat", key) {
		t.Fatal("over-burst heartbeat must be rejected")
	}
	// 通用桶已空：终端独立桶不受影响。
	if !allowAgentEndpointRate("/api/v1/agents/990105/terminal-work", key) {
		t.Fatal("terminal-work must have its own bucket (issue #95)")
	}
	// 反向：把终端桶刷满，心跳额度同样不受影响。
	resetAgentEndpointLimiters()
	tkey := "agent:990106"
	for i := 0; i < terminalEndpointBurst; i++ {
		if !allowAgentEndpointRate("/api/v1/agents/990106/terminal-output", tkey) {
			t.Fatalf("terminal-output %d within burst must pass", i+1)
		}
	}
	if allowAgentEndpointRate("/api/v1/agents/990106/terminal-output", tkey) {
		t.Fatal("over-burst terminal-output must be rejected")
	}
	if !allowAgentEndpointRate("/api/v1/agents/990106/heartbeat", tkey) {
		t.Fatal("heartbeat quota must be unaffected by terminal bucket")
	}
}
