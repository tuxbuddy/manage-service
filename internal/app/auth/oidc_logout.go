// oidc_logout.go RP 发起的统一身份登出（RP-Initiated Logout）中转。
//
// zeus 的 post_logout_redirect_uri 校验拒绝带 fragment 的地址（ValidRedirect
// 禁止 #），因此不能直接把控制台 hash 登录页 /#/manage/login 登记为回跳地址。
// 流程改为无 fragment 的中转端点：
//
//	GET /api/v1/auth/oidc/logout          清本地会话 → 302 zeus endsession
//	GET /api/v1/auth/oidc/logout/callback 校验 logout state → 302 /#/manage/login
//
// 当前不保存 IdP 的 id_token，因此向 endsession 传 client_id（不带 id_token_hint）；
// 若后续保存 id_token_hint，须按 zeus 对接标准 §4.3 改用 POST 表单提交，避免
// JWT 进入 URL。
package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/url"
	"strings"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

const (
	// OIDCLogoutStateCookieName 登出 state Cookie 名（HttpOnly，短 TTL）。
	OIDCLogoutStateCookieName = "manage_oidc_logout_state"
	// OIDCLogoutStateCookiePath 只在 OIDC 端点下发送/清除。
	OIDCLogoutStateCookiePath = "/api/v1/auth/oidc"
	// OIDCLogoutStateCookieMaxAge 登出 state Cookie 浏览器有效期（秒）。
	OIDCLogoutStateCookieMaxAge = 600
	// OIDCLogoutLandingURL 登出回跳后的控制台登录页（hash 路由，只在本地 302
	// 使用，不发给 zeus 做 post_logout_redirect_uri）。
	OIDCLogoutLandingURL = OIDCLoginPageURL
	oidcLogoutStateTTL   = 10 * time.Minute
)

// oidcPostLogoutRedirectURI 返回向 zeus 登记的 post_logout_redirect_uri：
// 显式配置优先（AUTH_OIDC_POST_LOGOUT_REDIRECT），否则由 RedirectURL 同源
// 推导 <origin>/api/v1/auth/oidc/logout/callback（无 fragment）。
func (s *Service) oidcPostLogoutRedirectURI() (string, error) {
	if v := strings.TrimSpace(s.oidc.PostLogoutRedirectURL); v != "" {
		return validatePostLogoutURI(v)
	}
	raw := strings.TrimSpace(s.oidc.RedirectURL)
	if raw == "" {
		return "", errors.New("oidc redirect_url is not configured")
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
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("oidc post logout redirect is invalid")
	}
	return raw, nil
}

// OIDCLogoutStart 生成登出 state 并返回跳转 zeus endsession 的地址（调用方负责
// 把 state 写入 HttpOnly Cookie）。使用 client_id 标识客户端；end_session_endpoint
// 来自 discovery。
func (s *Service) OIDCLogoutStart(ctx context.Context) (redirectURL, state string, err error) {
	if !s.OIDCEnabled() {
		return "", "", apperrors.Forbidden("OIDC login is disabled")
	}
	provider, _, err := s.oidcStack(ctx)
	if err != nil {
		return "", "", err
	}
	var meta struct {
		EndSessionEndpoint string `json:"end_session_endpoint"`
	}
	if err := provider.Claims(&meta); err != nil {
		return "", "", apperrors.Wrap(apperrors.CodeInternalError, "read oidc discovery failed", err)
	}
	endSession := strings.TrimSpace(meta.EndSessionEndpoint)
	if endSession == "" {
		return "", "", apperrors.New(apperrors.CodeInternalError, "oidc end_session_endpoint missing")
	}
	postLogout, err := s.oidcPostLogoutRedirectURI()
	if err != nil {
		return "", "", apperrors.New(apperrors.CodeInternalError, "oidc post logout redirect not configured")
	}
	state, err = oidcRandomToken()
	if err != nil {
		return "", "", apperrors.New(apperrors.CodeInternalError, "generate logout state failed")
	}
	u, err := url.Parse(endSession)
	if err != nil {
		return "", "", apperrors.New(apperrors.CodeInternalError, "invalid oidc end_session_endpoint")
	}
	q := u.Query()
	q.Set("client_id", s.oidc.ClientID)
	q.Set("post_logout_redirect_uri", postLogout)
	q.Set("state", state)
	u.RawQuery = q.Encode()
	return u.String(), state, nil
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
