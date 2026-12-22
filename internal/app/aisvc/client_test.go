package aisvc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// setup 假上游 + 已配置客户端；返回 client、最近请求头与请求体。
func setup(t *testing.T, handler http.HandlerFunc) (*Client, *http.Header, *string) {
	t.Helper()
	var header http.Header
	var body string
	if handler == nil {
		handler = func(w http.ResponseWriter, r *http.Request) {
			header = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			body = string(raw)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"echo":"ok"}}`))
		}
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	conf.GlobalConfig.AIService = conf.AIServiceConfig{BaseURL: srv.URL, TimeoutSec: 5,
		Token: "service-token"}
	t.Cleanup(func() { conf.GlobalConfig = old })
	client := Default()
	if !client.Configured() {
		t.Fatal("client should be configured")
	}
	return client, &header, &body
}

func TestPostUnwrapsEnvelopeAndAuth(t *testing.T) {
	client, header, _ := setup(t, nil)
	data, status, err := client.Post(context.Background(), "user-jwt", "/api/v2/ai/sessions/delete",
		map[string]string{"session_id": "s1"})
	if err != nil || status != 200 {
		t.Fatalf("post = %d err %v", status, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil || payload["echo"] != "ok" {
		t.Fatalf("data = %s err %v", string(data), err)
	}
	// 服务级令牌优先于用户 JWT。
	if got := header.Get("Authorization"); got != "Bearer service-token" {
		t.Fatalf("authorization = %q", got)
	}
	if got := header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type = %q", got)
	}
}

func TestGetWithoutTokenForwardsUserJWT(t *testing.T) {
	// 独立假上游 + 无服务级令牌的客户端：验证「空令牌 → 透传用户 JWT」。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer user-jwt-2" {
			t.Errorf("authorization = %q", got)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer srv.Close()
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	conf.GlobalConfig.AIService = conf.AIServiceConfig{BaseURL: srv.URL, TimeoutSec: 5}
	t.Cleanup(func() { conf.GlobalConfig = old })
	client := Default()
	if _, _, err := client.Get(context.Background(), "user-jwt-2", "/api/v2/ai/sessions", nil); err != nil {
		t.Fatalf("get: %v", err)
	}
}

func TestUpstreamErrorSurfacesMessage(t *testing.T) {
	client, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"code":1,"msg":"LLM_NOT_CONFIGURED"}`))
	})
	_, _, err := client.Get(context.Background(), "", "/api/v2/ai/models", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	var biz *apperrors.AppError
	if !errorsAs(err, &biz) || biz.BizCode != apperrors.CodeServiceUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestUpstreamMessageTruncatesOnUTF8Boundary(t *testing.T) {
	raw := []byte(strings.Repeat("上游错误", 100))
	got := upstreamMessage(raw)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated message is not valid UTF-8: %q", got)
	}
	if len(got) > 200 {
		t.Fatalf("truncated message too long: %d bytes", len(got))
	}
	if !strings.HasPrefix(string(raw), got) {
		t.Fatalf("message is not a prefix of raw body: %q", got)
	}
	if short := upstreamMessage([]byte("短错误")); short != "短错误" {
		t.Fatalf("short message changed: %q", short)
	}
}

func TestUpstream4xxMapsToBusinessCodes(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		upMsg    string
		wantCode int
	}{
		{"400", http.StatusBadRequest, "MISSING_KEYWORD", apperrors.CodeBadRequest},
		{"401", http.StatusUnauthorized, "UNAUTHORIZED", apperrors.CodeUnauthorized},
		{"403", http.StatusForbidden, "FORBIDDEN", apperrors.CodeForbidden},
		{"404", http.StatusNotFound, "SESSION_NOT_FOUND", apperrors.CodeNotFound},
		{"409", http.StatusConflict, "CONFLICT", apperrors.CodeConflict},
		{"429", http.StatusTooManyRequests, "RATE_LIMITED", apperrors.CodeTooManyRequests},
		{"418", http.StatusTeapot, "UNKNOWN_4XX", apperrors.CodeBadRequest},
		{"503", http.StatusServiceUnavailable, "DOWN", apperrors.CodeServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"code":1,"msg":"` + tc.upMsg + `"}`))
			})
			_, status, err := client.Get(context.Background(), "", "/api/v2/ai/sessions/1", nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if status != tc.status {
				t.Fatalf("upstream status = %d, want %d", status, tc.status)
			}
			var biz *apperrors.AppError
			if !errorsAs(err, &biz) {
				t.Fatalf("err = %T %v, want *AppError", err, err)
			}
			if biz.BizCode != tc.wantCode {
				t.Fatalf("biz code = %d, want %d", biz.BizCode, tc.wantCode)
			}
			if !strings.Contains(biz.Error(), "ai-service HTTP ") || !strings.Contains(biz.Error(), tc.upMsg) {
				t.Fatalf("message = %q, want HTTP status + upstream msg", biz.Error())
			}
		})
	}
	// ChatStream 同样保留 4xx 语义。
	client, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":1,"msg":"SESSION_NOT_FOUND"}`))
	})
	_, err := client.ChatStream(context.Background(), "", map[string]any{}, nil)
	var biz *apperrors.AppError
	if !errorsAs(err, &biz) || biz.BizCode != apperrors.CodeNotFound {
		t.Fatalf("chat stream err = %v, want not found", err)
	}
}

func errorsAs(err error, target **apperrors.AppError) bool {
	return errors.As(err, target)
}

func TestChatStreamParsesEvents(t *testing.T) {
	var captured string
	client, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		captured = "captured"
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: data\ndata: {\"session_id\": \"ss-1\"}\n\n"))
		_, _ = w.Write([]byte(": keepalive\n\n"))
		_, _ = w.Write([]byte("event: text\ndata: {\"delta\": \"he\"}\n\n"))
		_, _ = w.Write([]byte("event: text\ndata: {\"delta\": \"llo\"}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {\"finish_reason\": \"stop\"}\n\n"))
	})
	var events []string
	var text string
	sessionID, err := client.ChatStream(context.Background(), "jwt", map[string]any{
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	}, func(event string, data []byte) error {
		events = append(events, event)
		if event == "text" {
			var chunk struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(data, &chunk)
			text += chunk.Delta
		}
		return nil
	})
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if sessionID != "ss-1" {
		t.Fatalf("session id = %q", sessionID)
	}
	if text != "hello" {
		t.Fatalf("text = %q", text)
	}
	if len(events) != 4 { // data + text*2 + done
		t.Fatalf("events = %v", events)
	}
	if captured == "" {
		t.Fatal("request body not captured")
	}
}

func TestNotConfigured(t *testing.T) {
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })
	client := Default()
	if client.Configured() {
		t.Fatal("should not be configured")
	}
	if _, err := client.ChatStream(context.Background(), "", map[string]any{}, nil); err == nil {
		t.Fatal("expected not-configured error")
	}
}
