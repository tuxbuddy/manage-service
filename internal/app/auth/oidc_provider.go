package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// oidcHTTPClient 统一 discovery / token / JWKS / UserInfo 客户端：有界超时 +
// 调优连接池（复用 TLS 连接减少每次登录/回调的握手开销，避免 IdP 卡死登录面）。
var oidcHTTPClient = &http.Client{
	Timeout: oidcDiscoveryTimeout,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: time.Second,
	},
}

// oidcDiscoveryDocument 是 OIDC discovery 文档中本服务实际消费的字段。
type oidcDiscoveryDocument struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`

	ResponseTypesSupported            []string `json:"response_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	IDTokenSigningAlgValuesSupported  []string `json:"id_token_signing_alg_values_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

// validOIDCEndpoint 校验 discovery 返回的端点地址是绝对 http(s) URL（无凭据/片段）。
func validOIDCEndpoint(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && validOIDCURL(u)
}

// containsString 报告 list 是否含 want（逐字匹配，大小写敏感）。
func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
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
	Header    map[string]any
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
	for _, ep := range []struct{ name, value string }{
		{"authorization_endpoint", doc.AuthorizationEndpoint},
		{"token_endpoint", doc.TokenEndpoint},
		{"userinfo_endpoint", doc.UserinfoEndpoint},
		{"jwks_uri", doc.JWKSURI},
	} {
		if !validOIDCEndpoint(ep.value) {
			return nil, fmt.Errorf("oidc discovery missing or invalid %s", ep.name)
		}
	}
	if doc.EndSessionEndpoint != "" && !validOIDCEndpoint(doc.EndSessionEndpoint) {
		return nil, fmt.Errorf("oidc discovery invalid end_session_endpoint")
	}
	// 严格 OIDC：只接受授权码 + PKCE S256 + RS256 id_token 的 IdP（zeus 对接标准 §2）。
	if !containsString(doc.ResponseTypesSupported, "code") {
		return nil, fmt.Errorf("oidc discovery does not advertise response_type=code")
	}
	if !containsString(doc.CodeChallengeMethodsSupported, "S256") {
		return nil, fmt.Errorf("oidc discovery does not advertise PKCE S256")
	}
	if !containsString(doc.IDTokenSigningAlgValuesSupported, "RS256") {
		return nil, fmt.Errorf("oidc discovery does not advertise RS256 id_token")
	}
	if len(doc.TokenEndpointAuthMethodsSupported) > 0 &&
		!containsString(doc.TokenEndpointAuthMethodsSupported, "client_secret_basic") &&
		!containsString(doc.TokenEndpointAuthMethodsSupported, "client_secret_post") {
		return nil, fmt.Errorf("oidc discovery token endpoint does not support client_secret_basic/post")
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
		Header:  claims.Header,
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
