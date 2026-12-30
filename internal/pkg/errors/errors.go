// Package errors 业务错误：统一到 oekit/pkg/errors 的 BizError 载体。
// 同一进程只此一套 BizError；handler 可用 mw.Fail / resp.Fail 出口。
package errors

import (
	stderrors "errors"
	"time"

	ektErrors "github.com/oekit/pkg/errors"
)

// AppError 兼容别名 → oekit BizError（字段为 BizCode/HTTPCode/Message/Cause）。
type AppError = ektErrors.BizError

// 业务码与前端信封兼容。
const (
	CodeSuccess            = 0
	CodeBadRequest         = 1001
	CodeUnauthorized       = 1002
	CodeForbidden          = 1003
	CodeNotFound           = 1004
	CodeConflict           = 1005
	CodeInternalError      = 1006
	CodeServiceUnavailable = 1007
	CodeTooManyRequests    = 1008
	CodeDBError            = 1009
	// CodeMethodNotAllowed 路由存在但方法不匹配（issue #77）：405 专用业务码，
	// 让前端能把「方法写错」与「路径不存在」（CodeNotFound/404）区分开。
	CodeMethodNotAllowed = 1010
	// CodePayloadTooLarge 请求体超上限（issue #102）：413 专用业务码——
	// 客户端要能区分「体太大」（换分片上传/裁剪）与「请求格式错」（400）。
	CodePayloadTooLarge = 1011
	// Only a confirmed non-commit may invite another rule creation request.
	CodeAlertRuleNotWritten = 1012

	CodeTemplateNotFound    = 2001
	CodeTemplateCloneFailed = 2002
	CodeGenerateFailed      = 2003
	CodeTaskNotFound        = 2004
)

var codeMessages = map[int]string{
	CodeSuccess:             "success",
	CodeBadRequest:          "bad request",
	CodeUnauthorized:        "unauthorized",
	CodeForbidden:           "forbidden",
	CodeNotFound:            "not found",
	CodeConflict:            "conflict",
	CodeInternalError:       "internal server error",
	CodeServiceUnavailable:  "service unavailable",
	CodeTooManyRequests:     "too many requests",
	CodeDBError:             "database error",
	CodeMethodNotAllowed:    "method not allowed",
	CodePayloadTooLarge:     "payload too large",
	CodeAlertRuleNotWritten: "alert rule not created, database busy",
	CodeTemplateNotFound:    "template not found",
	CodeTemplateCloneFailed: "template clone failed",
	CodeGenerateFailed:      "generate failed",
	CodeTaskNotFound:        "task not found",
}

// HTTPStatusOf 业务码 → HTTP 状态。未收录非成功码 fail-loud 为 500。
func HTTPStatusOf(code int) int {
	switch code {
	case CodeSuccess:
		return 200
	case CodeBadRequest:
		return 400
	case CodeUnauthorized:
		return 401
	case CodeForbidden:
		return 403
	case CodeNotFound, CodeTemplateNotFound, CodeTaskNotFound:
		return 404
	case CodeConflict:
		return 409
	case CodeMethodNotAllowed:
		return 405
	case CodePayloadTooLarge:
		return 413
	case CodeTooManyRequests:
		return 429
	case CodeServiceUnavailable, CodeAlertRuleNotWritten:
		return 503
	default:
		return 500
	}
}

// New 创建业务错误（显式 HTTPCode）。
func New(code int, message string) *ektErrors.BizError {
	return ektErrors.NewBizErrorWithStatus(code, HTTPStatusOf(code), message)
}

// Wrap 包装底层错误（errors.As 可穿透）。
func Wrap(code int, message string, cause error) *ektErrors.BizError {
	return ektErrors.WrapBizErrorWithStatus(code, HTTPStatusOf(code), message, cause)
}

// MessageOf 只取业务错误里的可读描述，去掉 "biz_code:xxx http_code:xxx" 前缀。
// 用于把错误回给最终用户（例如批量导入的失败列表）时更友好。
func MessageOf(err error) string {
	if err == nil {
		return ""
	}
	var biz *ektErrors.BizError
	if stderrors.As(err, &biz) && biz != nil && biz.Message != "" {
		return biz.Message
	}
	return err.Error()
}

func GetMessage(code int) string {
	if msg, ok := codeMessages[code]; ok {
		return msg
	}
	return "unknown error"
}

func BadRequest(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeBadRequest)
	}
	return ektErrors.NewBizErrorWithStatus(CodeBadRequest, 400, message)
}

func Unauthorized(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeUnauthorized)
	}
	return ektErrors.NewBizErrorWithStatus(CodeUnauthorized, 401, message)
}

func Forbidden(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeForbidden)
	}
	return ektErrors.NewBizErrorWithStatus(CodeForbidden, 403, message)
}

func NotFound(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeNotFound)
	}
	return ektErrors.NewBizErrorWithStatus(CodeNotFound, 404, message)
}

// MethodNotAllowed 路由存在但 HTTP 方法不匹配（issue #77）：HTTP 405，
// handler 需自行补 Allow 头（见 middleware.RegisterFallbackHandlers）。
func MethodNotAllowed(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeMethodNotAllowed)
	}
	return ektErrors.NewBizErrorWithStatus(CodeMethodNotAllowed, 405, message)
}

func Conflict(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeConflict)
	}
	return ektErrors.NewBizErrorWithStatus(CodeConflict, 409, message)
}

func TooManyRequests(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeTooManyRequests)
	}
	return ektErrors.NewBizErrorWithStatus(CodeTooManyRequests, 429, message)
}

// PayloadTooLarge 请求体超过上限（issue #102）：提前拒绝（Content-Length
// 超限不入 handler，避免整包缓冲后的内存代价）。
func PayloadTooLarge(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodePayloadTooLarge)
	}
	return ektErrors.NewBizErrorWithStatus(CodePayloadTooLarge, 413, message)
}

func InternalError(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeInternalError)
	}
	return ektErrors.NewBizErrorWithStatus(CodeInternalError, 500, message)
}

func DBError(message string) *ektErrors.BizError {
	if message == "" {
		message = GetMessage(CodeDBError)
	}
	return ektErrors.NewBizErrorWithStatus(CodeDBError, 500, message)
}

// WrapDB 数据层错误统一包装：nil 透传，其余包 DBError 500。
// repository/agent 两域各自的 wrapDBError 语义单源（agent 版此前缺 nil 判断——
// 包装 nil 会凭空造出一条"数据库错误"）。
func WrapDB(err error) error {
	if err == nil {
		return nil
	}
	return Wrap(CodeDBError, "database error", err)
}

// IsAppError 穿透包装链识别业务错误（与 GetErrorCode 成对；测试作穿透探针）。
func IsAppError(err error) bool {
	_, ok := ektErrors.AsBizError(err)
	return ok
}

// GetErrorCode 取业务码；非业务错误返回 500。
func GetErrorCode(err error) int {
	if biz, ok := ektErrors.AsBizError(err); ok {
		return biz.BizCode
	}
	return CodeInternalError
}

// 确保 stderrors 仍被引用（包装链协作测试用 stdlib Is/As）。
var _ = stderrors.Is

// Only the owner of the whole upload may signal a safe replay. A sub-write
// wrapped in another operation (for example, metric projection after plugin
// data has committed) cannot make the entire request safe to repeat.
type refusedIngest struct{ biz *ektErrors.BizError }

func (e *refusedIngest) Error() string { return e.biz.Error() }
func (e *refusedIngest) Unwrap() error { return e.biz }

func RefusedIngest(message string, cause error) error {
	if cause == nil {
		return &refusedIngest{biz: New(CodeServiceUnavailable, message)}
	}
	return &refusedIngest{biz: Wrap(CodeServiceUnavailable, message, cause)}
}

func IsRefusedIngest(err error) bool {
	_, ok := err.(*refusedIngest)
	return ok
}

// RetryAfterer 标记「带 Retry-After 建议等待时长」的限流错误（issue #71 登录
// 分层节流）。HTTP 出口（resp.Fail）在写出响应前据此补 Retry-After 头，供
// 前端显示倒计时；业务码 / 状态 / 文案与普通 429 完全一致。
type RetryAfterer interface {
	RetryAfter() time.Duration
}

// retryAfterError 是携带 Retry-After 的业务错误，BizError 本体经 Unwrap 暴露，
// mw.Fail 的 AsBizError（errors.As）沿链仍能取到，信封输出零变化。
type retryAfterError struct {
	biz        *ektErrors.BizError
	retryAfter time.Duration
}

// Error 实现 error（转发 BizError 格式，日志口径一致）。
func (e *retryAfterError) Error() string { return e.biz.Error() }

// Unwrap 暴露内层 BizError，供 AsBizError / errors.As 穿透。
func (e *retryAfterError) Unwrap() error { return e.biz }

// RetryAfter 返回建议等待时长（已向上取整到秒的值由构造方写入）。
func (e *retryAfterError) RetryAfter() time.Duration { return e.retryAfter }

// AlertRuleNotWritten is a refusal of the complete create operation.
// A generic 503 or database error gives no such guarantee.
func AlertRuleNotWritten(cause error) error {
	return &retryAfterError{
		biz:        Wrap(CodeAlertRuleNotWritten, GetMessage(CodeAlertRuleNotWritten), cause),
		retryAfter: time.Second,
	}
}

// TooManyRetryAfter 创建带 Retry-After 的 429 业务错误；retryAfter 为负时归零。
func TooManyRetryAfter(message string, retryAfter time.Duration) error {
	if message == "" {
		message = GetMessage(CodeTooManyRequests)
	}
	if retryAfter < 0 {
		retryAfter = 0
	}
	return &retryAfterError{
		biz:        ektErrors.NewBizErrorWithStatus(CodeTooManyRequests, 429, message),
		retryAfter: retryAfter,
	}
}

// RetryAfterOf 沿错误链提取 Retry-After 建议时长；无则 ok=false。
func RetryAfterOf(err error) (time.Duration, bool) {
	var r RetryAfterer
	if stderrors.As(err, &r) && r != nil {
		return r.RetryAfter(), true
	}
	return 0, false
}
