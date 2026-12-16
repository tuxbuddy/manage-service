package parity

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func newAIProxyTestServer(t *testing.T, userJWT string) *server.Hertz {
	t.Helper()
	h := server.New(server.WithHostPorts("127.0.0.1:0"))
	h.Use(func(ctx context.Context, c *app.RequestContext) {
		ctx = authsvc.WithUser(ctx, &model.User{ID: 1, Username: "admin", IsSuperAdmin: true})
		if userJWT != "" {
			ctx = authsvc.WithToken(ctx, userJWT)
		}
		c.Next(ctx)
	})
	RegisterAIProxy(h)
	return h
}

func TestAIProxyForwardsUserJWTAndRequest(t *testing.T) {
	var gotAuth, gotPath, gotQuery, gotBody, gotCT string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotCT = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"models":[{"id":"m1"}]}}`))
	}))
	defer upstream.Close()
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{AIService: conf.AIServiceConfig{BaseURL: upstream.URL}}
	defer func() { conf.GlobalConfig = old }()

	h := newAIProxyTestServer(t, "user-jwt-1")
	if code, body := suPerform(h, http.MethodGet, "/api/v2/ai/models?type=all", ""); code != 200 || !strings.Contains(string(body), `"models"`) {
		t.Fatalf("GET proxy status=%d body=%s", code, body)
	}
	if gotAuth != "Bearer user-jwt-1" || gotPath != "/api/v2/ai/models" || gotQuery != "type=all" {
		t.Fatalf("forwarded auth=%q path=%q query=%q", gotAuth, gotPath, gotQuery)
	}

	payload := `{"session_id":"s1"}`
	rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v2/ai/sessions/rename",
		&ut.Body{Body: strings.NewReader(payload), Len: len(payload)}, ut.Header{Key: "Content-Type", Value: "application/json"})
	if rec.Code != 200 {
		t.Fatalf("POST proxy status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotBody != payload || !strings.HasPrefix(gotCT, "application/json") || gotPath != "/api/v2/ai/sessions/rename" {
		t.Fatalf("forwarded body=%q ct=%q path=%q", gotBody, gotCT, gotPath)
	}
}

func TestAIProxyPrefersServiceTokenAndStreamsSSE(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: chunk-1\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{AIService: conf.AIServiceConfig{BaseURL: upstream.URL, Token: "svc-token"}}
	defer func() { conf.GlobalConfig = old }()

	h := newAIProxyTestServer(t, "user-jwt-2")
	code, body := suPerform(h, http.MethodPost, "/api/v2/ai/chat", `{"message":"hi"}`)
	if code != 200 || !strings.Contains(string(body), "chunk-1") || !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("SSE proxy status=%d body=%s", code, body)
	}
	if gotAuth != "Bearer svc-token" {
		t.Fatalf("service token auth = %q", gotAuth)
	}
}
