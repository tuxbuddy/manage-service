// Package errors 业务错误：统一到 oekit/pkg/errors 的 BizError 载体。
// 同一进程只此一套 BizError；handler 可用 mw.Fail / resp.Fail 出口。
package errors

import (
	stderrors "errors"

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
	case CodeTooManyRequests:
		return 429
	case CodeServiceUnavailable:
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
