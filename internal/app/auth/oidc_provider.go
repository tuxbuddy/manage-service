package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	authjwt "github.com/oekit/authx/jwt"
	"github.com/oekit/authx/jwt/jwks"
	"golang.org/x/oauth2"
)

// oidc_provider.go OIDC RP 的最小平移实现：discovery 拉取 + JWKS 验签。
//
// 用 oekit/authx/jwt（RS256-only、强制 exp/iss/aud）+ authx/jwt/jwks
// （JWKS 拉取/缓存/kid 轮换/未知 kid 限流刷新）替代直接依赖
// coreos/go-oidc；换票仍由 golang.org/x/oauth2 完成。

const oidcDiscoveryTimeout = 10 * time.Second

// oidcHTTPClient 统一 discovery / JWKS 拉取客户端（有界超时，避免 IdP 卡死登录面）。
var oidcHTTPClient = &http.Client{Timeout: oidcDiscoveryTimeout}

// oidcDiscoveryDocument 是 OIDC discovery 文档中本服务实际消费的字段。
type oidcDiscoveryDocument struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
}

// oidcRPProvider 缓存 discovery 结果与 JWKS 验签器。
type oidcRPProvider struct {
	issuer    string
	discovery oidcDiscoveryDocument
	verifier  *jwks.JWKSVerifier
}

// oidcVerifiedClaims 是验签通过的 OIDC token 的规范化视图。
type oidcVerifiedClaims struct {
	Issuer    string
	Subject   string
	ExpiresAt time.Time
	IssuedAt  time.Time
	Claims    map[string]any
}

// newOIDCProvider 拉取 issuer 的 discovery 文档并构造验签器；任何字段缺失/
// issuer 不一致/网络失败都 fail-closed 返回 error（由调用方映射错误码）。
func newOIDCProvider(ctx context.Context, issuerURL string) (*oidcRPProvider, error) {
	issuer := strings.TrimRight(strings.TrimSpace(issuerURL), "/")
	if issuer == "" {
		return nil, fmt.Errorf("oidc discovery: issuer is empty")
	}
	wellKnown := issuer + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery request: %w", err)
	}
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("oidc discovery read: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc discovery %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var doc oidcDiscoveryDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("oidc discovery decode: %w", err)
	}
	if doc.Issuer != issuer {
		return nil, fmt.Errorf("oidc discovery issuer mismatch: configured %q, discovered %q", issuer, doc.Issuer)
	}
	if strings.TrimSpace(doc.AuthorizationEndpoint) == "" ||
		strings.TrimSpace(doc.TokenEndpoint) == "" ||
		strings.TrimSpace(doc.JWKSURI) == "" {
		return nil, fmt.Errorf("oidc discovery missing required endpoint (authorization/token/jwks)")
	}
	verifier, err := jwks.NewJWKSVerifier(doc.JWKSURI, jwks.WithHTTPClient(oidcHTTPClient))
	if err != nil {
		return nil, fmt.Errorf("oidc jwks verifier: %w", err)
	}
	return &oidcRPProvider{issuer: issuer, discovery: doc, verifier: verifier}, nil
}

// Endpoint 返回 oauth2 换票/授权端点。
func (p *oidcRPProvider) Endpoint() oauth2.Endpoint {
	return oauth2.Endpoint{
		AuthURL:  p.discovery.AuthorizationEndpoint,
		TokenURL: p.discovery.TokenEndpoint,
	}
}

// verifyToken 校验 RS256 签名、iss、aud、exp（零 leeway，保持原有严格语义），
// 并把注册声明与业务 claim 合并为 map 供调用方读取 nonce/sid/email 等字段。
func (p *oidcRPProvider) verifyToken(ctx context.Context, rawToken, clientID string) (*oidcVerifiedClaims, error) {
	claims, err := authjwt.Parse(rawToken, nil,
		authjwt.WithKeyIDResolver(p.verifier.ResolveKey),
		authjwt.WithExpectedIssuer(p.issuer),
		authjwt.WithAudience(clientID),
		authjwt.WithLeeway(0),
	)
	if err != nil {
		return nil, err
	}
	out := &oidcVerifiedClaims{
		Issuer:  claims.Issuer,
		Subject: claims.Subject,
		Claims:  make(map[string]any, len(claims.Extra)+8),
	}
	for k, v := range claims.Extra {
		out.Claims[k] = v
	}
	if claims.ExpiresAt != nil {
		out.ExpiresAt = claims.ExpiresAt.Time
		out.Claims["exp"] = claims.ExpiresAt.Unix()
	}
	if claims.IssuedAt != nil {
		out.IssuedAt = claims.IssuedAt.Time
		out.Claims["iat"] = claims.IssuedAt.Unix()
	}
	if claims.NotBefore != nil {
		out.Claims["nbf"] = claims.NotBefore.Unix()
	}
	if claims.ID != "" {
		out.Claims["jti"] = claims.ID
	}
	if claims.Issuer != "" {
		out.Claims["iss"] = claims.Issuer
	}
	if claims.Subject != "" {
		out.Claims["sub"] = claims.Subject
	}
	switch len(claims.Audience) {
	case 0:
	case 1:
		out.Claims["aud"] = claims.Audience[0]
	default:
		out.Claims["aud"] = []string(claims.Audience)
	}
	return out, nil
}
