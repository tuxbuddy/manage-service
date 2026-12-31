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
	"github.com/oekit/concurrency/ratelimit"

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

// limiterIdleTTL 是按 key 限流器的空闲回收时长：key 闲置超过该时长后
// 释放其令牌桶（防止来源 IP / agent 基数增长导致的内存无界膨胀）。
const limiterIdleTTL = 10 * time.Minute

// limiterMaxEntries 是按 key 限流器的容量护栏：表满时先触发空闲回收，
// 仍满则新 key 暂时被拒（安全方向，防哈希碰撞式内存打爆）。
const limiterMaxEntries = 1 << 16

// keyedTokenBucket retains a stable address. Test resets can overlap with
// in-flight HTTP workers. Retire the old table only once every reader has
// finished, so Close never races an Allow, even between SDK subtests.
type keyedTokenBucket struct {
	mu       sync.RWMutex
	table    *ratelimit.KeyedLimiter
	interval time.Duration
	burst    int
}

func newKeyedTokenBucket(interval time.Duration, burst int) *keyedTokenBucket {
	return &keyedTokenBucket{
		table:    newLimiterTable(interval, burst),
		interval: interval,
		burst:    burst,
	}
}

func (b *keyedTokenBucket) Allow(key string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.table.Allow(key)
}

func (b *keyedTokenBucket) resetForTest() {
	fresh := newLimiterTable(b.interval, b.burst)
	b.mu.Lock()
	old := b.table
	b.table = fresh
	b.mu.Unlock()
	_ = old.Close(context.Background())
}

func newLimiterTable(interval time.Duration, burst int) *ratelimit.KeyedLimiter {
	rps := 1.0 / interval.Seconds()
	return ratelimit.NewKeyedLimiterByFunc[string](
		func(string) ratelimit.Limiter { return ratelimit.NewTokenBucketFloat(rps, burst) },
		ratelimit.WithIdleTTL[string](limiterIdleTTL),
		ratelimit.WithMaxEntries[string](limiterMaxEntries),
	)
}

// sharedRegisterLimiters 按来源 IP 保存共享令牌注册路径的限流器。
var sharedRegisterLimiters = newKeyedTokenBucket(sharedRegisterInterval, sharedRegisterBurst)

// allowSharedRegister 判断该来源 IP 是否允许走共享令牌注册（超出速率返回 false）。
func allowSharedRegister(clientIP string) bool {
	return sharedRegisterLimiters.Allow(clientIP)
}

// resetSharedRegisterLimitersForTest 重置共享注册限流器（测试隔离）。
func resetSharedRegisterLimitersForTest() {
	sharedRegisterLimiters.resetForTest()
}

// agent 接入端点（注册之外）的限流参数（issue #34，按 agent 维度）：
// 平均 10 次/秒、突发 20。心跳 30s / 指标 15s 一次的正常节奏远在其下；
// 计量键优先取路径 agent_id（共享令牌与 per-agent 令牌同口径——同一只
// 节点不因凭据形态绕过限流），无 agent_id 的端点（清单拉取/开放模式）
// 按来源 IP。register 不在此列（共享注册路径已有 sharedRegisterLimiters）。
const (
	agentEndpointInterval = 100 * time.Millisecond
	agentEndpointBurst    = 20
)

// 终端拉取/回传端点的限流参数（issue #95）：与通用接入面同口径
// （interval/burst 相同、计量键相同），但独立成桶——终端打开后节点每
// 300ms 拉一次 terminal-work，共享桶会把同节点的心跳/指标/任务拉取挤成
// 429。注意：独立桶意味着「终端活跃时」该节点的接入预算变宽为两桶之和
// （每桶 10 rps·突发 20），这是把终端流量从心跳/指标里隔离出来的代价。
const (
	terminalEndpointInterval = 100 * time.Millisecond
	terminalEndpointBurst    = 20
)

// agentEndpointLimiters 按 "agent:<id>" / "ip:<addr>" 保存接入端点限流器。
var agentEndpointLimiters = newKeyedTokenBucket(agentEndpointInterval, agentEndpointBurst)

// terminalEndpointLimiters 终端端点独立桶（与 agentEndpointLimiters 同构）。
var terminalEndpointLimiters = newKeyedTokenBucket(terminalEndpointInterval, terminalEndpointBurst)

// fileEndpointLimiters 文件管理拉取/回传端点独立桶（与 terminal 同口径）：
// file-worker 空闲 3s、活跃 1s 轮询，避免与心跳/指标共享桶互相挤占。
var fileEndpointLimiters = newKeyedTokenBucket(terminalEndpointInterval, terminalEndpointBurst)

// isTerminalEndpointPath 判断是否终端拉取/回传端点（两面同路径模板）。
func isTerminalEndpointPath(path string) bool {
	return strings.HasSuffix(path, "/terminal-work") || strings.HasSuffix(path, "/terminal-output")
}

// isFileEndpointPath 判断是否文件管理拉取/回传端点（两面同路径模板）。
func isFileEndpointPath(path string) bool {
	return strings.HasSuffix(path, "/file-work") || strings.HasSuffix(path, "/file-result")
}

// allowAgentEndpointRate 按路径选择桶族后判断该计量键是否允许继续
// （超出速率返回 false）：终端/文件管理端点走各自独立桶，其余走通用接入桶。
func allowAgentEndpointRate(path, key string) bool {
	if isTerminalEndpointPath(path) {
		return terminalEndpointLimiters.Allow(key)
	}
	if isFileEndpointPath(path) {
		return fileEndpointLimiters.Allow(key)
	}
	return agentEndpointLimiters.Allow(key)
}

// allowAgentEndpoint 判断该计量键是否允许继续（超出速率返回 false）。
func allowAgentEndpoint(key string) bool {
	return agentEndpointLimiters.Allow(key)
}

// resetAgentEndpointLimitersForTest 重置接入端点限流器（测试隔离）。
func resetAgentEndpointLimitersForTest() {
	agentEndpointLimiters.resetForTest()
}

// resetTerminalEndpointLimitersForTest 重置终端端点限流器（测试隔离）。
func resetTerminalEndpointLimitersForTest() {
	terminalEndpointLimiters.resetForTest()
}

// resetFileEndpointLimitersForTest 重置文件管理端点限流器（测试隔离）。
func resetFileEndpointLimitersForTest() {
	fileEndpointLimiters.resetForTest()
}

// agentRateKey 返回接入端点的限流计量键：路径带 agent_id 时按 agent 维度，
// 否则按来源 IP。
func agentRateKey(c *app.RequestContext) string {
	if agentID, ok := AgentIDFromPath(string(c.Path())); ok {
		return "agent:" + strconv.FormatUint(agentID, 10)
	}
	return "ip:" + c.ClientIP()
}

// rejectAgentRateLimit 拒绝超出速率的接入请求（429）。
func rejectAgentRateLimit(ctx context.Context, c *app.RequestContext) {
	resp.Fail(ctx, c, apperrors.TooManyRequests("too many agent requests; slow down"))
	c.Abort()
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
			// 共享令牌接入面同样限流（issue #34）：同节点按 agent_id、无节点
			// 维度时按来源 IP；终端端点走独立桶（issue #95）。
			if !allowAgentEndpointRate(path, agentRateKey(c)) {
				rejectAgentRateLimit(ctx, c)
				return
			}
			c.Next(ctx)
			return
		}
		if provided != "" && svc != nil {
			if agentID, ok := AgentIDFromPath(path); ok {
				if _, err := svc.Authenticate(ctx, agentID, provided); err == nil {
					// per-agent 令牌按 agent 维度限流（认证成功才消耗配额——
					// 伪造令牌挤不掉真实节点的额度）；终端端点走独立桶
					//（issue #95：终端轮询不挤占心跳/指标的额度）。
					if !allowAgentEndpointRate(path, "agent:"+strconv.FormatUint(agentID, 10)) {
						rejectAgentRateLimit(ctx, c)
						return
					}
					c.Next(ctx)
					return
				} else if apperrors.GetErrorCode(err) == apperrors.CodeDBError {
					// 凭据存储不可用时仍拒绝接入。避免节点把暂时故障当作令牌失效。
					resp.Fail(ctx, c, apperrors.Wrap(apperrors.CodeServiceUnavailable,
						"agent authentication temporarily unavailable", err))
					c.Abort()
					return
				}
			}
		}
		if sharedToken == "" && provided == "" {
			// 开放模式（无任何凭据）：按来源 IP 限流兜底。
			if !allowAgentEndpointRate(path, "ip:"+c.ClientIP()) {
				rejectAgentRateLimit(ctx, c)
				return
			}
			c.Next(ctx)
			return
		}
		// 清单拉取是公开只读面（信任锚是签名与摘要，不是传输路径），与
		// bootstrap.go 里 RequireAuth 的豁免同口径：配了共享令牌时同样放行。
		// 原实现只在「未配共享令牌」的开放模式下放行，于是配了
		// AGENT_REGISTER_TOKEN 的生产环境会把清单挡在 401（invalid agent
		// token）——agent 永远拉不到清单，自助升级链路在控制面侧就断了。
		// 该端点不带 agent_id，没有 per-agent 凭据可校验，按来源 IP 限流。
		if path == releaseManifestPath {
			if !allowAgentEndpoint("ip:" + c.ClientIP()) {
				rejectAgentRateLimit(ctx, c)
				return
			}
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
// 运维任务 / 内核诊断任务 / 清单与指标 / K8s 元数据上报 / 物料下载 /
// 自助升级清单与事件上报）。
//
// 同一路径可能同时有控制台 GET（如 /agents/:id/inventory、/metrics/latest、
// /agents/:id/self-update-events），因此必须带 method 判断：清单与指标只有
// POST 属于 agent，GET 走控制台 JWT。
func IsAgentEndpoint(method, path string) bool {
	method = strings.ToUpper(strings.TrimSpace(method))
	if path == "/api/v1/agents/register" {
		return true
	}
	// 自助升级清单按 method 分流（无 agent_id，GET 时 agent 可选携带 X-Agent-Token）：
	// GET = 公开只读面（agent 拉清单，bootstrap RequireAuth 豁免 + 此处进
	// RequireAgentAuth 的限流放行）；POST = 控制台发布面（JWT + handler 内
	// requireUser）。POST 若也判 true，RequireAuth 的 skip 兜底会把它当 agent
	// 端点跳过 JWT 注入 ⇒ 发布恒 401 login required（M5 现网实测）。
	if path == releaseManifestPath {
		return method == "GET"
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
		strings.Contains(path, "/relay-certificates") ||
		strings.HasSuffix(path, "/terminal-work") || strings.HasSuffix(path, "/terminal-output") ||
		strings.HasSuffix(path, "/file-work") || strings.HasSuffix(path, "/file-result") ||
		strings.HasSuffix(path, "/cert-renew") {
		return true
	}
	if method == "POST" && (strings.HasSuffix(path, "/inventory") || strings.HasSuffix(path, "/metrics") ||
		strings.HasSuffix(path, "/topk") || strings.HasSuffix(path, "/plugin-data") ||
		strings.HasSuffix(path, "/self-update-events") || strings.HasSuffix(path, "/k8s-resources")) {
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
