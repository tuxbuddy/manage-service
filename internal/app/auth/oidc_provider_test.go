package auth

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

type oidcTestTransport func(*http.Request) (*http.Response, error)

func (rt oidcTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return rt(r)
}

// 换票只提交一种客户端凭据，且不能把密钥或授权码放到 URL。
func TestOIDCClientAuthentication(t *testing.T) {
	for _, method := range []string{"client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			m := newMockOIDCProvider(t)
			m.mutateDoc = func(d map[string]any) { d["token_endpoint_auth_methods_supported"] = []string{method} }
			s := newOIDCTestService(t, m, nil)
			base := m.srv.Client().Transport
			calls := 0
			s.oidcHTTP = &http.Client{Transport: oidcTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/token" {
					calls++
					if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.GetBody == nil {
						t.Fatal("unexpected token request")
					}
					body, err := r.GetBody()
					if err != nil {
						t.Fatal(err)
					}
					raw, err := io.ReadAll(body)
					_ = body.Close()
					if err != nil {
						t.Fatal(err)
					}
					form, err := url.ParseQuery(string(raw))
					if err != nil {
						t.Fatal(err)
					}
					id, secret, basic := r.BasicAuth()
					if method == "client_secret_basic" {
						if !basic || id != mockClientID || secret != s.oidc.ClientSecret || form.Has("client_secret") || form.Has("client_id") {
							t.Fatal("expected only HTTP Basic client credentials")
						}
					} else if basic || form.Get("client_id") != mockClientID || form.Get("client_secret") != s.oidc.ClientSecret {
						t.Fatal("expected only form client credentials")
					}
				}
				return base.RoundTrip(r)
			})}
			state, sealed := startOIDCFlow(t, s, m, map[string]any{"roles": []string{"admin"}, "app_roles": []string{"owner"}, "scope": "project.write", "project_id": 1})
			result, err := s.OIDCCallbackResult(context.Background(), "valid-code", state, sealed)
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 || result.View.IsSuperAdmin {
				t.Fatal("unexpected credential retry or privileged login")
			}
			ids, err := dao.NewProjectRepository().ListProjectIDsForUser(context.Background(), result.View.ID)
			if err != nil || len(ids) != 0 {
				t.Fatalf("unexpected project membership: %v", err)
			}
		})
	}
}

func TestOIDCRejectsInvalidIdentity(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	for name, claims := range map[string]map[string]any{
		"issuer":                        {"iss": "https://other.example.test"},
		"audience":                      {"aud": "not-this-client"},
		"untrusted additional audience": {"aud": []string{mockClientID, "other"}},
		"authorized party":              {"azp": "other"},
		"session missing":               {"sid": ""},
		"access token hash":             {"at_hash": "invalid"},
		"event token":                   {"events": map[string]any{backChannelLogoutEvent: map[string]any{}}},
		"wrong token type":              {"token_type": "access"},
		"blank subject":                 {"sub": " "},
	} {
		t.Run(name, func(t *testing.T) {
			state, sealed := startOIDCFlow(t, s, m, claims)
			result, err := s.OIDCCallbackResult(context.Background(), "valid-code", state, sealed)
			if OIDCErrorCode(err) != OIDCErrIDTokenInvalid || result == nil || result.View != nil || result.Token != "" {
				t.Fatalf("invalid identity should not create a session (code %q)", OIDCErrorCode(err))
			}
		})
	}
}

func TestOIDCRejectsInvalidLogoutEvent(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	now := time.Now()
	for name, patch := range map[string]map[string]any{
		"old":                {"iat": now.Add(-6 * time.Minute).Unix()},
		"future":             {"iat": now.Add(2 * time.Minute).Unix()},
		"excessive lifetime": {"exp": now.Add(6 * time.Minute).Unix()},
		"wrong event shape":  {"events": map[string]any{backChannelLogoutEvent: nil}},
		"present null nonce": {"nonce": nil},
	} {
		t.Run(name, func(t *testing.T) {
			claims := map[string]any{
				"iss": m.issuer, "aud": mockClientID, "sid": "test-session", "jti": nextTestJTI(),
				"iat": now.Unix(), "exp": now.Add(3 * time.Minute).Unix(),
				"events": map[string]any{backChannelLogoutEvent: map[string]any{}},
			}
			for k, v := range patch {
				claims[k] = v
			}
			if err := s.OIDCBackChannelLogout(context.Background(), signClaimsTyp(t, m, claims, "logout+jwt")); err == nil {
				t.Fatal("invalid logout event accepted")
			}
		})
	}
}

func TestOIDCTokenEndpointDoesNotRedirect(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	base := m.srv.Client().Transport
	calls := 0
	s.oidcHTTP = &http.Client{Transport: oidcTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/token" {
			calls++
			return &http.Response{Request: r, StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {m.issuer + "/other"}}, Body: io.NopCloser(strings.NewReader("private response text"))}, nil
		}
		if r.URL.Path == "/other" {
			t.Fatal("followed a credential-bearing redirect")
		}
		return base.RoundTrip(r)
	})}
	state, sealed := startOIDCFlow(t, s, m, nil)
	_, err := s.OIDCCallbackResult(context.Background(), "valid-code", state, sealed)
	if calls != 1 || OIDCErrorCode(err) != OIDCErrExchangeFailed || strings.Contains(err.Error(), "private response text") {
		t.Fatal("unexpected retry, error classification or response disclosure")
	}
}
