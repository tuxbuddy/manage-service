// auth.go 服务身份校验中间件（issue #19 判据 4）。
//
// 服务间调用纪律：调用链必须携带服务身份——RPC metadata 带 #17 的服务账号
// 密钥（键 x-api-key，对齐 HTTP 面 X-API-Key 头口径），**不复用人类 JWT**。
//
// 校验与 HTTP 面同一套语义（对账测试见 parity_test.go）：
//   - 凭据校验走同一个 auth.AuthenticateServiceAccount（前缀点查 +
//     sha256 常量时间比对 + 吊销/过期判定 + last_used 节流刷新），
//     拒绝文案与 HTTP 面逐字一致（invalid / revoked / expired）；
//   - scope 比对走 authsvc.AllowsServiceOperation，agents:observe 仅限 ObserveAgents。
//     方法风险级别口径与 HTTP 端点风险一致：RunCommand = write，其余业务
//     方法 = read；
//   - 成功装载同一套合成主体（svc:<name> + TokenMeta{api-key, 前缀} +
//     ServiceAccount 入 ctx），审计/敏感面口径与 HTTP 面同源。
//
// 缺省行为：**拒绝**（deny-by-default）。未携带密钥的业务调用直接 401，
// 文案指明 metadata 键与取凭据途径；探活 Ping 豁免（liveness/readiness
// 探针不携带凭据，与 HTTP 面健康检查 skip 同口径）。与 agent 接入面的
// 「共享令牌未配置 = 开放模式」不同：服务账号面（#17）在 HTTP 上本就没有
// 开放模式（无凭据一律 401），RPC 面沿用同一约定——先经 HTTP 控制面签发
// 服务账号，再带密钥调 RPC。
//
// 人类 JWT 显式拒绝：metadata 带 authorization（Bearer JWT）而无服务账号
// 密钥时，返回指明「RPC 面不收人类 JWT」的 401——判据 4 的可证伪表述，
// 而不是笼统的 invalid api key。
package rpcserver

import (
	"context"
	"strings"

	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/oekit/kitex/kitexmeta"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/rpcx"
)

// AuthorizationMetaKey 人类 JWT 的 metadata 键（对齐 HTTP Authorization 头）。
// RPC 面读到它只用于给出「不收人类 JWT」的明确拒绝，绝不当凭据解析。
const AuthorizationMetaKey = "authorization"

// exemptMethods 免鉴权方法：探活（与 HTTP 面健康检查 skip 同口径——
// 探针不携带凭据）。
var exemptMethods = map[string]bool{"Ping": true}

// 方法风险级别（与 HTTP 端点风险同口径：routeinv risk = read / write）。
const (
	riskRead  = "read"
	riskWrite = "write"
)

// ServiceAccountAuthMiddleware 服务身份校验中间件（装配进 Kitex server，
// 见 server.go）。auth 为 nil 时构造期已由 New 判错，这里不再防御。
func ServiceAccountAuthMiddleware(auth *authsvc.Service) endpoint.Middleware {
	return func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp interface{}) error {
			authed, err := authenticateRPC(auth, ctx, rpcMethod(ctx))
			if err != nil {
				return err
			}
			return next(authed, req, resp)
		}
	}
}

// rpcMethod 取当前调用的方法名（scope 风险映射与探活豁免用）。
// rpcinfo 缺失（理论上服务端中间件必有）时返回空串——非 Ping、按业务方法
// 走校验（fail-closed，不因元数据缺失意外豁免）。
func rpcMethod(ctx context.Context) string {
	ri := rpcinfo.GetRPCInfo(ctx)
	if ri == nil || ri.Invocation() == nil {
		return ""
	}
	return ri.Invocation().MethodName()
}

// authenticateRPC 校验核心（方法名显式传入，便于不经 rpcinfo 构造的单测）：
// 豁免方法原样放行；否则取 x-api-key → 同一服务账号库校验 → scope 比对 →
// 合成主体入 ctx。失败返回 401/403 BizError（与 HTTP 面同一套错误出口）。
func authenticateRPC(auth *authsvc.Service, ctx context.Context, method string) (context.Context, error) {
	if exemptMethods[method] {
		return ctx, nil
	}
	key, ok := apiKeyFromMeta(ctx)
	if !ok || strings.TrimSpace(key) == "" {
		// 人类 JWT 显式拒绝（判据 4：不复用人类 JWT）——先于「缺密钥」判定，
		// 让误把 HTTP 头习惯带到 RPC 的调用方拿到指路的文案。
		if authz, _ := kitexmeta.PersistentMeta(ctx, AuthorizationMetaKey); strings.TrimSpace(authz) != "" {
			return nil, apperrors.Unauthorized(
				"human JWT (authorization metadata) is not accepted on the RPC face; " +
					"use a service account api key (metadata x-api-key)")
		}
		return nil, apperrors.Unauthorized(
			"missing service account api key (metadata x-api-key); " +
				"issue one via the HTTP control plane — human JWT is not accepted on RPC")
	}
	sa, err := auth.AuthenticateServiceAccount(ctx, strings.TrimSpace(key))
	if err != nil {
		// invalid / revoked / expired 文案与 HTTP 面逐字一致（同一 store 同一方法）。
		return nil, err
	}
	risk := methodRisk(method)
	if !authsvc.AllowsServiceOperation(sa, risk, methodScope(method)) {
		return nil, apperrors.Forbidden(
			"api key scope [" + strings.Join(authsvc.ParseScopes(sa.Scopes), ",") + "] does not allow " +
				risk + " operations on this method")
	}
	// 合成主体入 ctx：审计记 svc:<name>（TokenMeta src=api-key、jti=密钥前缀），
	// 业务 handler 走既有 UserFrom 口径——与 HTTP 面同一套注入三件套。
	user, meta := authsvc.ServiceAccountPrincipal(sa)
	return authsvc.WithTokenInfo(
		authsvc.WithServiceAccount(authsvc.WithUser(ctx, user), sa), meta), nil
}

// apiKeyFromMeta 兼容旧 rpcx 的持久头和独立 SDK 的单跳瞬时头。
func apiKeyFromMeta(ctx context.Context) (string, bool) {
	return kitexmeta.Meta(ctx, rpcx.APIKeyMetaKey)
}

func methodScope(method string) string {
	switch method {
	case "ObserveAgents":
		return authsvc.ScopeObserveAgents
	case "GetAgent", "ListAgents":
		return authsvc.ScopeReadAgents
	case "GetRepository", "ListRepositoryTask":
		return authsvc.ScopeReadRepositories
	case "GetCommandAction":
		return authsvc.ScopeCommandStatus
	}
	return ""
}

// methodRisk 方法 → 风险级别（与 HTTP 端点风险同口径）。
// RunCommand 是写面（命令下发改变目标节点状态），其余业务方法为查询读面。
func methodRisk(method string) string {
	if method == "RunCommand" {
		return riskWrite
	}
	return riskRead
}
