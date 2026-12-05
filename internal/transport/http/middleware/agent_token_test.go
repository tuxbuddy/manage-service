package middleware

import "testing"

func TestIsAgentEndpoint(t *testing.T) {
	cases := map[string]bool{
		"/api/v1/agents/register":         true,
		"/api/v1/agents/42/heartbeat":     true,
		"/api/v1/agents":                  false,
		"/api/v1/agents/42":               false,
		"/api/v1/agents/42/status":        false,
		"/api/v1/agents/register/extra":   false,
		"/api/v1/projects/1/repositories": false,
	}
	for path, want := range cases {
		if got := IsAgentEndpoint(path); got != want {
			t.Fatalf("IsAgentEndpoint(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestValidAgentToken(t *testing.T) {
	if !validAgentToken("secret", "secret") {
		t.Fatal("matching token rejected")
	}
	if validAgentToken("secret", "") || validAgentToken("secret", "secreT") {
		t.Fatal("invalid token accepted")
	}
}
