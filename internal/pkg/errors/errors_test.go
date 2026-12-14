package errors

import (
	stderrors "errors"
	"fmt"
	"testing"
	"time"
)

// 回归 #3：GetErrorCode / IsAppError 必须穿透包装链识别 AppError
// （旧实现用类型断言，包装一层后错误码静默塌成 1006）。
func TestWrappedAppErrorRecognized(t *testing.T) {
	appErr := NotFound("user not found")

	cases := []struct {
		name     string
		err      error
		wantCode int
		wantIs   bool
	}{
		{name: "未包装", err: appErr, wantCode: CodeNotFound, wantIs: true},
		{name: "包装一层", err: fmt.Errorf("查询用户 %d 失败: %w", 42, appErr), wantCode: CodeNotFound, wantIs: true},
		{
			name:     "包装两层",
			err:      fmt.Errorf("service: %w", fmt.Errorf("dao: %w", appErr)),
			wantCode: CodeNotFound,
			wantIs:   true,
		},
		{name: "外来错误", err: stderrors.New("boom"), wantCode: CodeInternalError, wantIs: false},
		{name: "nil", err: nil, wantCode: CodeInternalError, wantIs: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := GetErrorCode(tc.err); got != tc.wantCode {
				t.Errorf("GetErrorCode = %d, want %d", got, tc.wantCode)
			}
			if got := IsAppError(tc.err); got != tc.wantIs {
				t.Errorf("IsAppError = %v, want %v", got, tc.wantIs)
			}
		})
	}
}

// AppError 的 Unwrap 链应与标准库 errors.Is/As 协作。
func TestAppErrorUnwrapChain(t *testing.T) {
	cause := stderrors.New("root cause")
	wrapped := fmt.Errorf("ctx: %w", Wrap(CodeBadRequest, "bad", cause))

	if !stderrors.Is(wrapped, cause) {
		t.Error("errors.Is 应能沿 Unwrap 链找到根因")
	}
	var appErr *AppError
	if !stderrors.As(wrapped, &appErr) || appErr.BizCode != CodeBadRequest {
		t.Error("errors.As 应能识别包装链中的 AppError")
	}
}

// 回归 issue #71：TooManyRetryAfter 必须同时是「可识别的 429 业务错误」
// （mw.Fail 的 AsBizError 沿 Unwrap 取信封）与「带 Retry-After 的错误」
// （resp.Fail 据此写响应头）；两种读取互不干扰。
func TestTooManyRetryAfter(t *testing.T) {
	err := TooManyRetryAfter("登录失败次数过多，请 60 秒后再试", time.Minute)

	if code := GetErrorCode(err); code != CodeTooManyRequests {
		t.Fatalf("GetErrorCode = %d, want %d", code, CodeTooManyRequests)
	}
	if msg := MessageOf(err); msg != "登录失败次数过多，请 60 秒后再试" {
		t.Fatalf("MessageOf = %q, want 中文提示原样透出", msg)
	}
	secs, ok := RetryAfterOf(err)
	if !ok || secs != time.Minute {
		t.Fatalf("RetryAfterOf = %v %v, want 60s", secs, ok)
	}
	// 包装后仍可提取（errors.As 沿链）。
	wrapped := fmt.Errorf("login: %w", err)
	if secs, ok := RetryAfterOf(wrapped); !ok || secs != time.Minute {
		t.Fatalf("wrapped RetryAfterOf = %v %v, want 60s", secs, ok)
	}
	// 普通错误无 Retry-After；负值归零（HTTP 出口按 n>0 跳过写头）。
	if _, ok := RetryAfterOf(NotFound("x")); ok {
		t.Fatal("plain error must not carry Retry-After")
	}
	if secs, ok := RetryAfterOf(TooManyRetryAfter("慢着", -time.Second)); !ok || secs != 0 {
		t.Fatalf("negative retryAfter = %v %v, want 0", secs, ok)
	}
}
