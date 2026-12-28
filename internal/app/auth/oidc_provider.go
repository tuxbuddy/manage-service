package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	zeus "code.murphyyi.com/base-services/zeus/sdk"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// oidc_provider.go 把 OIDC 协议细节委托给 Zeus SDK v0.2.0（zeus.New 的
// Begin / Exchange / UserInfo / VerifyLogout / EndSession）。
//
// 本服务保留自己的登录态、用户映射和 Cookie 会话：SDK Client 只管协议，不
// 接管浏览器会话存储。AUTH_OIDC_PUBLIC_ORIGINS 支持多入口时，每个回调地址
// 各缓存一个 Client（SDK 的 RedirectURL 是 Client 级配置）。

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

// oidcSDKClient 返回绑定指定 redirect_uri 的 SDK Client；首次调用完成 discovery，
// 之后按 redirect_uri 复用（多副本之间 discovery 缓存各自独立，不影响协议结果）。
func (s *Service) oidcSDKClient(ctx context.Context, redirectURI string) (*zeus.Client, error) {
	if !s.OIDCEnabled() {
		return nil, oidcError(OIDCErrSSODisabled, apperrors.Forbidden("OIDC login is disabled"))
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		return nil, oidcError(OIDCErrInternal, apperrors.New(apperrors.CodeInternalError, "oidc redirect_uri missing"))
	}
	// 持锁完成首次 discovery：并发登录共享同一个 Client（只拉一次 discovery），
	// 与旧实现的 SingleFlight 语义一致。
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.oidcClients != nil {
		if c := s.oidcClients[redirectURI]; c != nil {
			return c, nil
		}
	}

	httpClient := s.oidcHTTP
	if httpClient == nil {
		httpClient = oidcHTTPClient
	}
	discoveryCtx, cancel := context.WithTimeout(ctx, oidcDiscoveryTimeout)
	defer cancel()
	client, err := zeus.New(discoveryCtx, zeus.Config{
		Issuer:       s.oidc.IssuerURL,
		ClientID:     s.oidc.ClientID,
		ClientSecret: s.oidc.ClientSecret,
		RedirectURL:  redirectURI,
		Scopes:       s.oidcScopes(),
		HTTPClient:   httpClient,
	})
	if err != nil {
		return nil, oidcError(OIDCErrProviderUnavailable,
			apperrors.Wrap(apperrors.CodeInternalError, "oidc discovery failed", err))
	}
	if s.oidcClients == nil {
		s.oidcClients = make(map[string]*zeus.Client)
	}
	s.oidcClients[redirectURI] = client
	return client, nil
}

// oidcAnySDKClient 返回任意一个可用的 SDK Client（back-channel 通知只依赖
// issuer/JWKS/client_id，与 redirect_uri 无关）。
func (s *Service) oidcAnySDKClient(ctx context.Context) (*zeus.Client, error) {
	redirectURI, err := s.oidcDefaultRedirectURI()
	if err != nil {
		return nil, oidcError(OIDCErrInternal, apperrors.New(apperrors.CodeInternalError, "oidc redirect_uri missing"))
	}
	return s.oidcSDKClient(ctx, redirectURI)
}

// oidcDefaultRedirectURI 返回固定回调优先、否则白名单首个入口的同源回调。
func (s *Service) oidcDefaultRedirectURI() (string, error) {
	if raw := strings.TrimSpace(s.oidc.RedirectURL); raw != "" {
		return raw, nil
	}
	for _, origin := range s.oidc.PublicOrigins {
		if n := normalizeOrigin(origin); n != "" {
			return n + "/api/v1/auth/oidc/callback", nil
		}
	}
	return "", errors.New("oidc redirect_url is not configured")
}

// classifyOIDCProtocolError 把 SDK 的哨兵/OAuth 错误映射为既有白名单错误码。
func classifyOIDCProtocolError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, zeus.ErrSubject) || errors.Is(err, zeus.ErrToken) {
		return oidcError(OIDCErrIDTokenInvalid, apperrors.Unauthorized("oidc token validation failed: "+err.Error()))
	}
	if errors.Is(err, zeus.ErrAccessDenied) {
		return oidcError(OIDCErrIDPError, apperrors.Unauthorized("oidc access denied"))
	}
	if errors.Is(err, zeus.ErrCallback) {
		return oidcError(OIDCErrExchangeFailed, apperrors.Unauthorized("oidc callback invalid or expired"))
	}
	var oauthErr *zeus.OAuthError
	if errors.As(err, &oauthErr) {
		if oauthErr.Code == "temporarily_unavailable" || oauthErr.Status >= 500 {
			return oidcError(OIDCErrProviderUnavailable, apperrors.New(apperrors.CodeInternalError,
				"oidc provider temporarily unavailable: "+oauthErr.Error()))
		}
		return oidcError(OIDCErrExchangeFailed, apperrors.Unauthorized("oidc token request failed: "+oauthErr.Error()))
	}
	return oidcError(OIDCErrProviderUnavailable, apperrors.Wrap(apperrors.CodeInternalError, "oidc provider request failed", err))
}
