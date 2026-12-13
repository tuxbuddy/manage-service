package middleware

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"golang.org/x/time/rate"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// AgentTokenHeader 是 agent 接入端点使用的令牌头。
const AgentTokenHeader = "X-Agent-Token"

// RegisterTokenHeader 是一次性注册令牌头（注册时使用）。
const RegisterTokenHeader = "X-Register-Token"

// 共享令牌注册路径的限流参数（按来源 IP）：长期凭据一旦泄露可被刷量批量注册，
// 一次性令牌路径天然防重放、无需限流。平均 5 次/分钟、突发 5。
const (
	sharedRegisterInterval = 12 * time.Second
	sharedRegisterBurst    = 5
)

// sharedRegisterLimiters 按来源 IP 保存共享令牌注册路径的限流器。
var sharedRegisterLimiters sync.Map

// allowSharedRegister 判断该来源 IP 是否允许走共享令牌注册（超出速率返回 false）。
func allowSharedRegister(clientIP string) bool {
	limiter, _ := sharedRegisterLimiters.LoadOrStore(clientIP,
		rate.NewLimiter(rate.Every(sharedRegisterInterval), sharedRegisterBurst))
	return limiter.(*rate.Limiter).Allow()
}

// RequireAgentAuth 保护 agent 接入端点：
//   - 注册：onetimeOnly 时只接受一次性注册令牌（X-Register-Token，交给业务层
//     校验），共享令牌注册路径关闭（显式放开时按来源 IP 限流）；
//   - 心跳/仓库配置：共享 token（存量 agent 兼容），或与路径 agent_id 绑定的
//     per-agent token；
//   - sharedToken 为空且未开启 onetimeOnly 时保持开放模式（bootstrap 启动告警），
//     但请求里带了令牌就必须有效。
func RequireAgentAuth(svc *agentapp.Service, sharedToken string, onetimeOnly bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		path := string(c.Path())
		if !IsAgentEndpoint(string(c.Method()), path) {
			c.Next(ctx)
			return
		}
		provided := strings.TrimSpace(string(c.GetHeader(AgentTokenHeader)))
		if path == "/api/v1/agents/register" {
			registerToken := strings.TrimSpace(string(c.GetHeader(RegisterTokenHeader)))
			usingShared := sharedToken != "" &&
				(validAgentToken(sharedToken, provided) || validAgentToken(sharedToken, registerToken))
			if onetimeOnly {
				// 仅一次性注册令牌：共享令牌注册路径关闭（含放进 X-Register-Token
				// 的兼容写法），拒绝时给出明确语义而非误当一次性令牌消费。
				if usingShared {
					resp.Fail(ctx, c, apperrors.Forbidden(
						"shared register token is disabled; use a one-time register token"))
					c.Abort()
					return
				}
				if registerToken == "" {
					resp.Fail(ctx, c, apperrors.Unauthorized("agent register token required"))
					c.Abort()
					return
				}
				c.Next(ctx)
				return
			}
			// 共享令牌注册路径：按来源 IP 限流（issue #2，防批量注册）。
			if usingShared && !allowSharedRegister(c.ClientIP()) {
				resp.Fail(ctx, c, apperrors.TooManyRequests("too many register attempts from this source; slow down"))
				c.Abort()
				return
			}
			if sharedToken == "" || usingShared || registerToken != "" {
				c.Next(ctx)
				return
			}
			resp.Fail(ctx, c, apperrors.Unauthorized("agent register token required"))
			c.Abort()
			return
		}
		if sharedToken != "" && validAgentToken(sharedToken, provided) {
			c.Next(ctx)
			return
		}
		if provided != "" && svc != nil {
			if agentID, ok := AgentIDFromPath(path); ok {
				if _, err := svc.Authenticate(ctx, agentID, provided); err == nil {
					c.Next(ctx)
					return
				}
			}
		}
		if sharedToken == "" && provided == "" {
			c.Next(ctx)
			return
		}
		// 开放模式（未配共享令牌）下的清单拉取：该端点不带 agent_id，没有
		// per-agent 凭据可校验，平面开放即放行（与 register 的开放语义一致）。
		if sharedToken == "" && path == releaseManifestPath {
			c.Next(ctx)
			return
		}
		resp.Fail(ctx, c, apperrors.Unauthorized("invalid agent token"))
		c.Abort()
	}
}

// RequireAgentCertMatch 在 mTLS 监听器上要求客户端证书，并把证书 CN 绑定到路径 agent_id。
// register 端点允许任意有效客户端证书（首装证书由外部签发）。
func RequireAgentCertMatch(require bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		path := string(c.Path())
		state, ok := connectionTLSState(c)
		if !ok || len(state.PeerCertificates) == 0 {
			// 首装注册允许无客户端证书：注册令牌校验通过后由服务端签发证书。
			if path == "/api/v1/agents/register" || !require {
				c.Next(ctx)
				return
			}
			resp.Fail(ctx, c, apperrors.Unauthorized("client certificate required"))
			c.Abort()
			return
		}
		commonName := strings.TrimSpace(state.PeerCertificates[0].Subject.CommonName)
		if commonName == "" {
			resp.Fail(ctx, c, apperrors.Unauthorized("client certificate has no common name"))
			c.Abort()
			return
		}
		if path != "/api/v1/agents/register" {
			agentID, ok := AgentIDFromPath(path)
			if !ok || strconv.FormatUint(agentID, 10) != commonName {
				resp.Fail(ctx, c, apperrors.Forbidden("client certificate does not match agent_id"))
				c.Abort()
				return
			}
		}
		c.Next(ctx)
	}
}

// releaseManifestPath 自助升级清单拉取端点（manage-agent#38 M4）。
const releaseManifestPath = "/api/v1/agent-releases/manifest"

// IsAgentEndpoint 判断是否为 agent 接入端点（注册 / 心跳 / 仓库配置 / 命令任务 /
// 运维任务 / 内核诊断任务 / 清单与指标上报 / 物料下载 / 自助升级清单与事件上报）。
//
// 同一路径可能同时有控制台 GET（如 /agents/:id/inventory、/metrics/latest、
// /agents/:id/self-update-events），因此必须带 method 判断：清单与指标只有
// POST 属于 agent，GET 走控制台 JWT。
func IsAgentEndpoint(method, path string) bool {
	method = strings.ToUpper(strings.TrimSpace(method))
	if path == "/api/v1/agents/register" {
		return true
	}
	// 自助升级清单（无 agent_id，agent 可选携带 X-Agent-Token）。
	if path == releaseManifestPath {
		return true
	}
	if !strings.HasPrefix(path, "/api/v1/agents/") {
		return false
	}
	// 自助升级事件上报：只有 POST 是 agent 面，GET 是控制台查询。
	if method == "POST" && strings.Contains(path, "/self-update-events") {
		return true
	}
	if strings.HasSuffix(path, "/heartbeat") {
		return true
	}
	if strings.Contains(path, "/repository-configs") || strings.Contains(path, "/command-tasks") ||
		strings.Contains(path, "/ops-tasks") || strings.Contains(path, "/diagnosis-tasks") ||
		strings.HasSuffix(path, "/cert-renew") {
		return true
	}
	if method == "POST" && (strings.HasSuffix(path, "/inventory") || strings.HasSuffix(path, "/metrics") ||
		strings.HasSuffix(path, "/plugin-data")) {
		return true
	}
	if strings.HasPrefix(path, "/api/v1/agents/") && strings.Contains(path, "/artifacts") {
		return method == "POST" || strings.HasSuffix(path, "/download")
	}
	return false
}

// AgentIDFromPath 从 /api/v1/agents/<id>/... 提取 agent_id。
func AgentIDFromPath(path string) (uint64, bool) {
	rest, ok := strings.CutPrefix(path, "/api/v1/agents/")
	if !ok {
		return 0, false
	}
	segment, _, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseUint(segment, 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}
	return id, true
}

func validAgentToken(configured, provided string) bool {
	return subtle.ConstantTimeCompare([]byte(provided), []byte(configured)) == 1
}

// connectionTLSState 读取 TLS 连接状态；非 TLS 连接返回 false。
func connectionTLSState(c *app.RequestContext) (tls.ConnectionState, bool) {
	conn := c.GetConn()
	if conn == nil {
		return tls.ConnectionState{}, false
	}
	if tlsConn, ok := conn.(interface{ ConnectionState() tls.ConnectionState }); ok {
		return tlsConn.ConnectionState(), true
	}
	return tls.ConnectionState{}, false
}
