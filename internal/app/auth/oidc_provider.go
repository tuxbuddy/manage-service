package auth

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

const (
	oidcDiscoveryTimeout = 10 * time.Second
	maxOIDCTokenSize     = 64 << 10
)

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

// 仅保留服务端 HTTPS 客户端。禁止把授权码、客户端凭据或访问令牌跟随重定向转发。
func oidcClient(base *http.Client) *http.Client {
	c := &http.Client{Timeout: oidcDiscoveryTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	if base != nil {
		c.Transport = base.Transport
		if base.Timeout > 0 && base.Timeout < c.Timeout {
			c.Timeout = base.Timeout
		}
	}
	return c
}

// 多个白名单入口共用同一 issuer 和 JWKS，回调地址只绑定到本次登录。
type oidcProvider struct {
	issuer     string
	client     *http.Client
	provider   *oidc.Provider
	verifier   *oidc.IDTokenVerifier
	endpoint   oauth2.Endpoint
	endSession string
}

type oidcMetadata struct {
	JWKS          string   `json:"jwks_uri"`
	EndSession    string   `json:"end_session_endpoint"`
	ResponseTypes []string `json:"response_types_supported"`
	PKCE          []string `json:"code_challenge_methods_supported"`
	Algorithms    []string `json:"id_token_signing_alg_values_supported"`
	Methods       []string `json:"token_endpoint_auth_methods_supported"`
}

// 服务端仅信任配置的 issuer 所在的 HTTPS 主机和端口。浏览器回调另按配置或白名单选择。
func oidcEndpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !validOIDCURL(u) || u.Scheme != "https" || strings.ContainsAny(raw, "?#") {
		return ""
	}
	return u.Host
}

func validOIDCEndpoint(raw string) bool {
	return oidcEndpointHost(raw) != ""
}

func discoverOIDC(ctx context.Context, issuer, clientID string, client *http.Client) (*oidcProvider, error) {
	issuerHost := oidcEndpointHost(issuer)
	if issuerHost == "" {
		return nil, errors.New("invalid OIDC issuer")
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, client), oidcDiscoveryTimeout)
	defer cancel()
	p, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, errors.New("OIDC discovery failed")
	}
	var doc oidcMetadata
	if err := p.Claims(&doc); err != nil || !slices.Contains(doc.ResponseTypes, "code") ||
		!slices.Contains(doc.PKCE, "S256") || !slices.Contains(doc.Algorithms, "RS256") {
		return nil, errors.New("incompatible OIDC provider metadata")
	}
	ep := p.Endpoint()
	for _, raw := range []string{ep.AuthURL, ep.TokenURL, doc.JWKS, p.UserInfoEndpoint(), doc.EndSession} {
		if !strings.EqualFold(issuerHost, oidcEndpointHost(raw)) {
			return nil, errors.New("invalid OIDC endpoint")
		}
	}
	// 明确选择一种客户端认证方式，避免自动探测时用同一授权码重试。
	switch {
	case doc.Methods == nil || slices.Contains(doc.Methods, "client_secret_basic"):
		ep.AuthStyle = oauth2.AuthStyleInHeader
	case slices.Contains(doc.Methods, "client_secret_post"):
		ep.AuthStyle = oauth2.AuthStyleInParams
	default:
		return nil, errors.New("unsupported OIDC client authentication method")
	}
	verifier := p.Verifier(&oidc.Config{ClientID: clientID, SupportedSigningAlgs: []string{oidc.RS256}})
	return &oidcProvider{issuer: issuer, client: client, provider: p, verifier: verifier, endpoint: ep, endSession: doc.EndSession}, nil
}

func (s *Service) oidcProviderFor(ctx context.Context) (*oidcProvider, error) {
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.provider != nil {
		return s.provider, nil
	}
	p, err := discoverOIDC(ctx, s.oidc.IssuerURL, s.oidc.ClientID, oidcClient(s.oidcHTTP))
	if err != nil {
		return nil, oidcError(OIDCErrProviderUnavailable, apperrors.New(apperrors.CodeInternalError, err.Error()))
	}
	s.provider = p
	return p, nil
}

func (s *Service) authorizationConfig(p *oidcProvider, redirect string) oauth2.Config {
	return oauth2.Config{ClientID: s.oidc.ClientID, ClientSecret: s.oidc.ClientSecret,
		Endpoint: p.endpoint, RedirectURL: redirect, Scopes: s.oidcScopes()}
}

// 签名、算法、issuer、aud 和 exp 由 go-oidc 校验。仅对已经验证的 JWT
// 检查应用额外要求的 kid 和用途，避免把登录、登出和业务令牌混用。
func validOIDCHeader(raw string, logout bool) bool {
	header, _, ok := strings.Cut(raw, ".")
	if !ok {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(header)
	var h struct {
		KeyID string          `json:"kid"`
		Type  json.RawMessage `json:"typ"`
	}
	if err != nil || json.Unmarshal(b, &h) != nil || strings.TrimSpace(h.KeyID) == "" {
		return false
	}
	if !logout && h.Type == nil {
		return true
	}
	var typ string
	if json.Unmarshal(h.Type, &typ) != nil {
		return false
	}
	if logout {
		return typ == "logout+jwt"
	}
	return typ == "JWT"
}

type oidcIdentity struct {
	idToken, issuer, subject, sid string
	claims                        map[string]any
}

func invalidIdentity() error {
	return oidcError(OIDCErrIDTokenInvalid, apperrors.Unauthorized("invalid OIDC identity"))
}

func (p *oidcProvider) exchange(ctx context.Context, cfg oauth2.Config, code string, rec oidcState) (*oidcIdentity, error) {
	ctx = oidc.ClientContext(ctx, p.client)
	t, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(rec.Verifier))
	if err != nil {
		// OAuth 提供方的报错正文可能包含敏感数据，不透传到日志或浏览器。
		if classifyOIDCExchangeError(err) == OIDCErrProviderUnavailable {
			return nil, oidcError(OIDCErrProviderUnavailable, apperrors.New(apperrors.CodeInternalError, "OIDC provider unavailable"))
		}
		return nil, oidcError(OIDCErrExchangeFailed, apperrors.Unauthorized("OIDC exchange failed"))
	}
	raw, _ := t.Extra("id_token").(string)
	if raw == "" || len(raw) > maxOIDCTokenSize || !strings.EqualFold(t.TokenType, "Bearer") ||
		!t.Valid() || t.Expiry.IsZero() || time.Until(t.Expiry) > 24*time.Hour || strings.ContainsAny(t.AccessToken, " \r\n\t") {
		return nil, invalidIdentity()
	}
	id, err := p.verifier.Verify(ctx, raw)
	if err != nil || !validOIDCHeader(raw, false) || id.Issuer != p.issuer || len(id.Audience) != 1 || id.Subject == "" ||
		strings.TrimSpace(id.Subject) != id.Subject || id.IssuedAt.IsZero() || id.IssuedAt.After(time.Now().Add(time.Minute)) ||
		!id.IssuedAt.Before(id.Expiry) || subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(rec.Nonce)) != 1 {
		return nil, invalidIdentity()
	}
	if id.AccessTokenHash != "" && id.VerifyAccessToken(t.AccessToken) != nil {
		return nil, invalidIdentity()
	}
	var claims map[string]any
	if id.Claims(&claims) != nil {
		return nil, invalidIdentity()
	}
	// 退出事件与业务令牌不能用来建立登录会话。
	_, event := claims["events"]
	_, tokenType := claims["token_type"]
	if azp, ok := claims["azp"]; event || tokenType || (ok && azp != cfg.ClientID) {
		return nil, invalidIdentity()
	}
	sid, _ := claims["sid"].(string)
	if strings.TrimSpace(sid) == "" || sid != strings.TrimSpace(sid) {
		return nil, invalidIdentity()
	}
	info, err := p.provider.UserInfo(ctx, oauth2.StaticTokenSource(t))
	if err != nil {
		return nil, oidcError(OIDCErrProviderUnavailable, apperrors.New(apperrors.CodeInternalError, "OIDC userinfo unavailable"))
	}
	if info.Subject != id.Subject {
		return nil, invalidIdentity()
	}
	return &oidcIdentity{idToken: raw, issuer: id.Issuer, subject: id.Subject, sid: sid, claims: claims}, nil
}

const logoutWindow = 5 * time.Minute

// 只接受带 sid 的会话级通知。跨副本去重和原子吊销由现有数据库事务完成。
func (p *oidcProvider) verifyLogout(ctx context.Context, raw string) (*oidc.LogoutToken, error) {
	if len(raw) > maxOIDCTokenSize {
		return nil, apperrors.Unauthorized("invalid OIDC logout token")
	}
	ev, err := p.verifier.VerifyLogout(oidc.ClientContext(ctx, p.client), raw)
	now := time.Now()
	if err != nil || !validOIDCHeader(raw, true) || len(ev.Audience) != 1 ||
		strings.TrimSpace(ev.SessionID) == "" || strings.TrimSpace(ev.SessionID) != ev.SessionID ||
		ev.Issuer != p.issuer || strings.TrimSpace(ev.TokenID) == "" || ev.IssuedAt.Before(now.Add(-logoutWindow)) ||
		ev.IssuedAt.After(now.Add(time.Minute)) || !ev.IssuedAt.Before(ev.Expiry) || ev.Expiry.Sub(ev.IssuedAt) > logoutWindow {
		return nil, apperrors.Unauthorized("invalid OIDC logout token")
	}
	var claims struct {
		Events map[string]json.RawMessage `json:"events"`
	}
	var event map[string]json.RawMessage
	if ev.Claims(&claims) != nil || json.Unmarshal(claims.Events[backChannelLogoutEvent], &event) != nil || event == nil {
		return nil, apperrors.Unauthorized("invalid OIDC logout event")
	}
	return ev, nil
}
