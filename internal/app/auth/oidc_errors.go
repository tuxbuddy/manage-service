// oidc_errors.go OIDC 登录错误码（URL 只带 code，原始细节只进服务端日志）。
package auth

import (
	"errors"
	"net"
	"net/url"

	"golang.org/x/oauth2"
)

// 统一错误码（与设计文档 §4.3 / 前端文案映射逐字一致）。
const (
	OIDCErrSSODisabled         = "sso_disabled"
	OIDCErrStateInvalid        = "state_invalid"
	OIDCErrIDPError            = "idp_error"
	OIDCErrExchangeFailed      = "exchange_failed"
	OIDCErrIDTokenInvalid      = "id_token_invalid"
	OIDCErrProviderUnavailable = "provider_unavailable"
	OIDCErrAccountDisabled     = "account_disabled"
	OIDCErrAccountLinkDenied   = "account_link_denied"
	OIDCErrInternal            = "internal_error"
)

// OIDCError 携带前端错误码的 OIDC 流程错误（Unwrap 保留底层 apperrors）。
type OIDCError struct {
	Code string
	Err  error
}

func (e *OIDCError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *OIDCError) Unwrap() error { return e.Err }

// oidcError 包装错误码；错误消息仍保留底层细节供服务端日志。
func oidcError(code string, err error) error {
	return &OIDCError{Code: code, Err: err}
}

// OIDCErrorCode 取错误码；非 OIDCError 一律 internal_error（fail-closed）。
func OIDCErrorCode(err error) string {
	var oe *OIDCError
	if errors.As(err, &oe) && oe.Code != "" {
		return oe.Code
	}
	return OIDCErrInternal
}

// classifyOIDCExchangeError 区分换票失败原因：IdP 返回的 OAuth 错误（如
// invalid_grant / 授权码重放）→ exchange_failed；网络层错误 → provider_unavailable。
func classifyOIDCExchangeError(err error) string {
	if err == nil {
		return OIDCErrExchangeFailed
	}
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		if re.ErrorCode == "temporarily_unavailable" || (re.Response != nil && re.Response.StatusCode >= 500) {
			return OIDCErrProviderUnavailable
		}
		return OIDCErrExchangeFailed
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return OIDCErrProviderUnavailable
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return OIDCErrProviderUnavailable
	}
	return OIDCErrExchangeFailed
}
