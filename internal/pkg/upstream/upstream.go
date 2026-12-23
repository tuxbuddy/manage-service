// Package upstream 带熔断的出站 HTTP 调用封套（读全响应体形态）。
// repository-node 与 clickhouse 两处同一骨架（typed 状态错误 → breaker
// 4xx 可接受 → ErrCircuitOpen 由调用方映射自己的友好文案）的单源。
// 流式消费形态（ai 上游返回 ReadCloser、错误词表走 apperrors）不适用，
// 保持独立实现。
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/pkg/stringx"
)

// errBodyLimit 是错误响应体在 StatusError 里的截断上限（错误文案不是
// 存储通道，上游排障页可能很大，不值得整段搬运）。
const errBodyLimit = 300

// StatusError 携带出站响应状态码；4xx 视为可接受（配置/参数类错误），
// 不推动熔断。Kind 为空时 Error 前缀 "upstream"，否则用调用方给的组件名。
type StatusError struct {
	Kind string
	Code int
	Body string
}

func (e *StatusError) Error() string {
	kind := e.Kind
	if kind == "" {
		kind = "upstream"
	}
	return fmt.Sprintf("%s: HTTP %d: %s", kind, e.Code, e.Body)
}

// Call 在熔断器保护下执行一次 HTTP 调用并读全响应体（上限 limit 字节）。
// 非 2xx 返回 *StatusError（错误体截断 300 字节）；4xx 计为可接受。
// 返回的熔断错误（含 ErrCircuitOpen）由调用方映射各自的友好文案。
func Call(ctx context.Context, b breaker.Breaker, client *http.Client, limit int64,
	kind string, buildReq func() (*http.Request, error),
) ([]byte, error) {
	var raw []byte
	err := b.DoWithAcceptable(ctx, func() error {
		req, reqErr := buildReq()
		if reqErr != nil {
			return reqErr
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return doErr
		}
		defer resp.Body.Close()
		var reader io.Reader = resp.Body
		if limit > 0 {
			// 多读 1 字节用于识别超限，避免静默截断后把残缺内容当作成功响应。
			reader = io.LimitReader(resp.Body, limit+1)
		}
		raw, doErr = io.ReadAll(reader)
		if doErr != nil {
			return doErr
		}
		if limit > 0 && int64(len(raw)) > limit {
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				body, _ := stringx.TruncBytes(string(raw), errBodyLimit)
				return &StatusError{Kind: kind, Code: resp.StatusCode, Body: body}
			}
			raw = nil
			return fmt.Errorf("upstream response exceeds %d bytes", limit)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := stringx.TruncBytes(string(raw), errBodyLimit)
			return &StatusError{Kind: kind, Code: resp.StatusCode, Body: body}
		}
		return nil
	}, func(callErr error) bool {
		// 注意：DoWithAcceptable 对 nil（成功）也走该谓词，成功必须判为可接受；
		// 否则每次成功调用都会被计为失败，熔断器恒开。
		if callErr == nil {
			return true
		}
		var se *StatusError
		return errors.As(callErr, &se) && se.Code >= 400 && se.Code < 500
	})
	return raw, err
}
