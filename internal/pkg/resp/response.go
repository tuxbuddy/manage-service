// Package resp 统一 JSON 响应信封（模板自管）。
// 错误路径底层为 oekit BizError；可用 Fail 走 mw.Fail 出口。
package resp

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	mw "github.com/oekit/middleware"
	ektErrors "github.com/oekit/pkg/errors"

	"github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

type Response struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

type PageData struct {
	List     interface{} `json:"list"`
	Total    int64       `json:"total"`
	Page     int         `json:"page"`
	PageSize int         `json:"page_size"`
}

func Success(c *app.RequestContext, data interface{}) {
	c.JSON(consts.StatusOK, Response{
		Code:    errors.CodeSuccess,
		Message: errors.GetMessage(errors.CodeSuccess),
		Data:    data,
	})
}

func SuccessWithMessage(c *app.RequestContext, message string, data interface{}) {
	c.JSON(consts.StatusOK, Response{
		Code:    errors.CodeSuccess,
		Message: message,
		Data:    data,
	})
}

// failBiz 写出 BizError：HTTP 用 HTTPCode（0 则按业务码映射）。
func failBiz(c *app.RequestContext, err *ektErrors.BizError) {
	status := err.HTTPCode
	if status == 0 {
		status = errors.HTTPStatusOf(err.BizCode)
	}
	c.JSON(status, Response{
		Code:    err.BizCode,
		Message: err.Message,
	})
}

// Fail 走 oekit mw.Fail（推荐 handler 使用）。
// 错误链携带 Retry-After（apperrors.RetryAfterer，issue #71 登录分层节流）
// 时先补响应头再写出——前端据此显示倒计时；秒数向上取整。
func Fail(ctx context.Context, c *app.RequestContext, err error) {
	if errors.IsRefusedIngest(err) {
		c.Header("Retry-After", "1")
		c.Header("X-Manage-Ingest", "refused")
	} else if secs, ok := errors.RetryAfterOf(err); ok {
		if n := int(math.Ceil(secs.Seconds())); n > 0 {
			c.Response.Header.Set("Retry-After", strconv.Itoa(n))
		}
	}
	mw.Fail(ctx, c, err)
}

// Error 按业务码输出默认文案错误。
func Error(c *app.RequestContext, code int) {
	failBiz(c, errors.New(code, errors.GetMessage(code)))
}

// ErrorWithMessage 自定义文案错误。
func ErrorWithMessage(c *app.RequestContext, code int, message string) {
	failBiz(c, errors.New(code, message))
}

// ErrorWithData 附带业务数据的错误响应。
func ErrorWithData(c *app.RequestContext, code int, message string, data interface{}) {
	status := errors.HTTPStatusOf(code)
	if data == nil {
		c.JSON(status, Response{Code: code, Message: message})
		return
	}
	c.JSON(status, Response{Code: code, Message: message, Data: data})
}

// bindBodyErrorPrefix 是 hertz BindAndValidate 对非法请求体的固定前缀
// （见 hertz/pkg/app/server/binding/default.go）。
const bindBodyErrorPrefix = "bind body failed"

// normalizeBindErrorMessage 把底层 JSON 解析细节收敛成统一对外文案，避免把
// "invalid character 'b' looking for beginning of value" 这类实现细节抛给前端。
func normalizeBindErrorMessage(message string) string {
	if strings.HasPrefix(strings.TrimSpace(message), bindBodyErrorPrefix) {
		return "request body is not valid JSON"
	}
	return strings.TrimSpace(message)
}

func BadRequest(c *app.RequestContext, message string) {
	failBiz(c, errors.BadRequest(normalizeBindErrorMessage(message)))
}

func NotFound(c *app.RequestContext, message string) {
	failBiz(c, errors.NotFound(message))
}

func InternalError(c *app.RequestContext, message string) {
	failBiz(c, errors.InternalError(message))
}

func Unauthorized(c *app.RequestContext, message string) {
	failBiz(c, errors.Unauthorized(message))
}

func DBError(c *app.RequestContext, message string) {
	failBiz(c, errors.DBError(message))
}

func Page(c *app.RequestContext, list interface{}, total int64, page, pageSize int) {
	Success(c, PageData{
		List:     list,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	})
}
