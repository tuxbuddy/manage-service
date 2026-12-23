// oidc_logout.go RP 发起的统一身份登出（RP-Initiated Logout）。
//
// 标准流程（zeus 对接标准 §4.3）：
//
//	GET /api/v1/auth/oidc/logout          清本地会话 → 返回自动提交的 POST 表单页
//	                                      （id_token_hint + post_logout_redirect_uri + state）
//	GET /api/v1/auth/oidc/logout/callback 校验 logout state → 302 /#/manage/login
//
// zeus endsession 校验 post_logout_redirect_uri 拒绝带 fragment 的地址（ValidRedirect
// 禁止 #），因此回跳地址使用无 fragment 的中转端点 /api/v1/auth/oidc/logout/callback。
// 登录时加密保存在服务端会话的 id_token 只通过 POST 表单提交，不进入 URL；旧会话
// 没有保存 id_token 时回退提交 client_id（zeus 支持无 hint 时按 client_id 解析 client）。
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

const (
	// OIDCLogoutStateCookieName 登出 state Cookie 名前缀（HttpOnly，短 TTL）。
	// 实际写入按 state 派生独立名称（见 OIDCLogoutStateCookieNameFor），并发退出
	// 互不覆盖；固定名仅作滚动发版期间旧 Cookie 的读取/清理兼容。
	OIDCLogoutStateCookieName = "manage_oidc_logout_state"
	// OIDCLogoutStateCookiePath 只在 OIDC 端点下发送/清除。
	OIDCLogoutStateCookiePath = "/api/v1/auth/oidc"
	// OIDCLogoutStateCookieMaxAge 登出 state Cookie 浏览器有效期（秒）。
	OIDCLogoutStateCookieMaxAge = 600
	// OIDCLogoutLandingURL 登出回跳后的控制台登录页（hash 路由，只在本地 302
	// 使用，不发给 zeus 做 post_logout_redirect_uri）。
	OIDCLogoutLandingURL = OIDCLoginPageURL
	oidcLogoutStateTTL   = 10 * time.Minute
	oidcLogoutStateAAD   = "manage-service/oidc-logout-state/v1"
)

// OIDCLogoutStateCookieNameFor 返回该 logout state 对应的 Cookie 名（按 state 派生
// 16 hex），并发退出互不覆盖；空 state 回落固定名。
func OIDCLogoutStateCookieNameFor(state string) string {
	if strings.TrimSpace(state) == "" {
		return OIDCLogoutStateCookieName
	}
	sum := sha256.Sum256([]byte(oidcLogoutStateAAD + "\x00" + state))
	return OIDCLogoutStateCookieName + "_" + hex.EncodeToString(sum[:8])
}

// OIDCLogoutParams RP-Initiated Logout 的 POST 表单参数。
type OIDCLogoutParams struct {
	// EndSessionEndpoint discovery 返回的 zeus endsession 地址（表单 action）。
	EndSessionEndpoint string
	// Form 提交给 endsession 的表单字段：id_token_hint（或 client_id）、
	// post_logout_redirect_uri、state。
	Form url.Values
	// State 本次登出的 state（待写入浏览器 Cookie，回调时比对）。
	State string
}

// oidcPostLogoutRedirectURI 返回向 zeus 登记的 post_logout_redirect_uri：
// 显式配置优先（AUTH_OIDC_POST_LOGOUT_REDIRECT），否则沿用登录的固定地址或白名单入口，同源
// 推导 <origin>/api/v1/auth/oidc/logout/callback（无 fragment）。
func (s *Service) oidcPostLogoutRedirectURI(requestOrigin string) (string, error) {
	raw, err := s.resolveRedirectURI(requestOrigin)
	if err != nil {
		return "", err
	}
	if v := strings.TrimSpace(s.oidc.PostLogoutRedirectURL); v != "" {
		return validatePostLogoutURI(v)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("oidc redirect_url is invalid")
	}
	return validatePostLogoutURI(u.Scheme + "://" + u.Host + "/api/v1/auth/oidc/logout/callback")
}

// validatePostLogoutURI 与 zeus ValidRedirect 同口径：绝对 http(s) 地址、
// 无 userinfo、不得带 fragment（zeus 明确拒绝 `#`——这正是需要中转端点的原因）。
func validatePostLogoutURI(raw string) (string, error) {
	if strings.ContainsAny(raw, "#\\") {
		return "", errors.New("oidc post logout redirect must not contain fragment or backslash")
	}
	u, err := url.Parse(raw)
	if err != nil || !validOIDCURL(u) {
		return "", errors.New("oidc post logout redirect is invalid")
	}
	return raw, nil
}

// OIDCLogoutStart 生成登出 state 与 zeus endsession 的 POST 表单参数。
// id_token_hint 非空时按标准优先提交 hint（不放进 URL）；为空（旧会话或本地口令会话）
// 时回退提交 client_id，由 zeus 按 client_id 解析客户端与回跳白名单。
func (s *Service) OIDCLogoutStart(ctx context.Context, requestOrigin, idTokenHint string) (*OIDCLogoutParams, error) {
	if !s.OIDCEnabled() {
		return nil, apperrors.Forbidden("OIDC login is disabled")
	}
	postLogout, err := s.oidcPostLogoutRedirectURI(requestOrigin)
	if err != nil {
		return nil, apperrors.BadRequest("invalid oidc post logout redirect or origin")
	}
	provider, _, err := s.oidcStack(ctx)
	if err != nil {
		return nil, err
	}
	endSession := strings.TrimSpace(provider.discovery.EndSessionEndpoint)
	if endSession == "" {
		return nil, apperrors.New(apperrors.CodeInternalError, "oidc end_session_endpoint missing")
	}
	if !validOIDCEndpoint(endSession) {
		return nil, apperrors.New(apperrors.CodeInternalError, "invalid oidc end_session_endpoint")
	}
	state, err := oidcRandomToken()
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "generate logout state failed")
	}
	form := url.Values{}
	form.Set("post_logout_redirect_uri", postLogout)
	form.Set("state", state)
	if hint := strings.TrimSpace(idTokenHint); hint != "" {
		form.Set("id_token_hint", hint)
	} else {
		form.Set("client_id", s.oidc.ClientID)
	}
	return &OIDCLogoutParams{EndSessionEndpoint: endSession, Form: form, State: state}, nil
}

// OIDCLogoutCallback 校验 zeus 回跳携带的 logout state 与本浏览器发起登出时
// 种下的 state Cookie 一致（常量时间比对；缺失/不一致一律拒绝）。
func (s *Service) OIDCLogoutCallback(queryState, cookieState string) error {
	if !s.OIDCEnabled() {
		return apperrors.Forbidden("OIDC login is disabled")
	}
	queryState = strings.TrimSpace(queryState)
	cookieState = strings.TrimSpace(cookieState)
	if queryState == "" || cookieState == "" {
		return apperrors.BadRequest("invalid or expired logout state")
	}
	if subtle.ConstantTimeCompare([]byte(queryState), []byte(cookieState)) != 1 {
		return apperrors.BadRequest("invalid or expired logout state")
	}
	return nil
}
