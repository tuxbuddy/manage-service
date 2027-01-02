// service_account.go 服务账号（API Key）鉴权中间件（issue #17）。
//
// 平台客户端（fuxi 等无人值守服务）以 X-API-Key: msk_... 调用 /api/v1，
// 作为 Bearer JWT 的替代凭据：密钥哈希校验 → 吊销/过期判定 → scope 与
// 端点风险比对（read/write/admin，规则单源 middleware.RiskLevel）→ 装载
// 合成主体进 ctx（审计记 svc:<name>，与人类账号同一套 UserFrom 口径）。
//
// 限流镜像 agentEndpointLimiters 形态（issue #34）：按 key 维度的成功
// 请求限速 + 按来源 IP 的整体尝试限速（防前缀枚举打库）。失败限速先于
// 查库，预算耗尽的伪造流量拿 429 而不是继续打唯一索引。
package middleware

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// APIKeyHeader 服务账号密钥请求头。
const APIKeyHeader = "X-API-Key"

// AgentObservationPath 仅观察凭据可用的唯一 HTTP 业务路由。
const AgentObservationPath = "/api/v1/agent-observations"

// ServiceReadScope maps exact, registered GET paths only. Never authorize
// unknown subpaths or mutations by path prefix.
func ServiceReadScope(method, path string) string {
	if method != "GET" {
		return ""
	}
	switch path {
	case AgentObservationPath:
		return authsvc.ScopeObserveAgents
	case "/api/v1/projects/:project_id/k8s-inventory":
		return authsvc.ScopeReadK8s
	case "/api/v1/agents", "/api/v1/agents/:agent_id", "/api/v1/projects", "/api/v1/projects/:project_id/clusters":
		return authsvc.ScopeReadAgents
	case "/api/v1/repositories/:repository_id", "/api/v1/repositories/:repository_id/tasks":
		return authsvc.ScopeReadRepositories
	case "/api/v1/command-actions/:action_id":
		return authsvc.ScopeCommandStatus
	}
	return ""
}

// 服务账号限流参数：
//   - 按 key（成功请求）：10 次/秒、突发 20 —— 与 agent 接入端点同口径；
//   - 按来源 IP（全部尝试，含伪造）：20 次/秒、突发 20 —— 单 IP 的枚举
//     流量在查库前被拦住，合法多 key 同 IP 客户端不受影响。
const (
	saKeyInterval = 100 * time.Millisecond
	saKeyBurst    = 20
	saIPInterval  = 50 * time.Millisecond
	saIPBurst     = 20
)

// serviceAccountLimiters 按 "sa:<id>" 保存成功请求限流器。
var serviceAccountLimiters = newKeyedTokenBucket(saKeyInterval, saKeyBurst)

// serviceAccountIPLimiters 按来源 IP 保存尝试限流器（查库前拦截）。
var serviceAccountIPLimiters = newKeyedTokenBucket(saIPInterval, saIPBurst)

// allowServiceAccountRequest 该服务账号是否还有成功请求配额。
func allowServiceAccountRequest(id uint64) bool {
	return serviceAccountLimiters.Allow("sa:" + strconv.FormatUint(id, 10))
}

// allowServiceAccountIP 该来源 IP 是否还有 API Key 尝试配额（查库前调用）。
func allowServiceAccountIP(clientIP string) bool {
	return serviceAccountIPLimiters.Allow(clientIP)
}

// ResetServiceAccountLimitersForTest 清空服务账号限流器（测试隔离用：
// 进程内限流器表跨用例残留会让同一 key/ID 的配额被上一个用例耗掉）。
func ResetServiceAccountLimitersForTest() {
	serviceAccountLimiters.resetForTest()
	serviceAccountIPLimiters.resetForTest()
}

// authenticateServiceAccount 校验 X-API-Key 并装载服务账号主体。
// 成功时自行 c.Next(注入 ctx)；失败时写出响应并 Abort——调用方直接 return。
func authenticateServiceAccount(ctx context.Context, c *app.RequestContext,
	auth *authsvc.Service, apiKey string,
) {
	// 尝试限速先于查库：伪造流量到点即 429，不打唯一索引。
	if !allowServiceAccountIP(c.ClientIP()) {
		c.Header("Retry-After", "1")
		resp.Fail(ctx, c, apperrors.TooManyRequests("too many api key attempts; slow down"))
		c.Abort()
		return
	}
	sa, err := auth.AuthenticateServiceAccount(ctx, apiKey)
	if err != nil {
		resp.Fail(ctx, c, err)
		c.Abort()
		return
	}
	// 成功请求按 key 限速（认证成功才消耗配额——伪造 key 挤不掉真实额度）。
	if !allowServiceAccountRequest(sa.ID) {
		c.Header("Retry-After", "1")
		resp.Fail(ctx, c, apperrors.TooManyRequests("too many requests for this api key; slow down"))
		c.Abort()
		return
	}
	// scope 校验（issue #17 判据 2）：admin ⊇ write ⊇ read，风险级别与
	// docs/routes.json 的 risk 字段同源（middleware.RiskLevel）。
	// Use the registered route just like routeinv. A concrete project or
	// resource ID would never match parameterized administrative routes.
	path := c.FullPath()
	if path == "" {
		path = string(c.Path())
	}
	risk := RiskLevel(string(c.Method()), path)
	if risk != RiskRead && workflowPath(path) {
		resp.Fail(ctx, c, apperrors.Forbidden("workflow changes require an authenticated user"))
		c.Abort()
		return
	}
	operation := ServiceReadScope(string(c.Method()), c.FullPath())
	if !authsvc.AllowsServiceOperation(sa, risk, operation) {
		scopes := authsvc.ParseScopes(sa.Scopes)
		resp.Fail(ctx, c, apperrors.Forbidden(
			"api key scope ["+strings.Join(scopes, ",")+"] does not allow "+risk+
				" operations on this endpoint"))
		c.Abort()
		return
	}
	// 合成主体入 ctx：审计记 svc:<name>，业务 handler 走既有 UserFrom 口径；
	// ServiceAccountFrom 供敏感面（如服务账号自管理）拒绝机器凭据。
	user, meta := authsvc.ServiceAccountPrincipal(sa)
	c.Next(authsvc.WithTokenInfo(
		authsvc.WithServiceAccount(authsvc.WithUser(ctx, user), sa), meta))
}
