package middleware

import "testing"

func TestIsAgentEndpoint(t *testing.T) {
	cases := []struct {
		method string
		path   string
		want   bool
	}{
		{"POST", "/api/v1/agents/register", true},
		{"POST", "/api/v1/agents/42/heartbeat", true},
		{"GET", "/api/v1/agents/42/repository-configs", true},
		{"POST", "/api/v1/agents/42/repository-configs/7/ack", true},
		{"GET", "/api/v1/agents/42/command-tasks", true},
		{"POST", "/api/v1/agents/42/command-tasks/7/result", true},
		{"GET", "/api/v1/agents/42/ops-tasks", true},
		{"POST", "/api/v1/agents/42/ops-tasks/7/result", true},
		{"POST", "/api/v1/agents/42/inventory", true},
		{"GET", "/api/v1/agents/42/inventory", false},
		{"POST", "/api/v1/agents/42/metrics", true},
		{"GET", "/api/v1/agents/42/metrics/latest", false},
		{"GET", "/api/v1/agents/42/artifacts/7/download", true},
		{"GET", "/api/v1/agents", false},
		{"GET", "/api/v1/agents/42", false},
		{"PATCH", "/api/v1/agents/42/status", false},
		{"POST", "/api/v1/agents/register/extra", false},
		{"GET", "/api/v1/projects/1/repositories", false},
	}
	for _, tc := range cases {
		if got := IsAgentEndpoint(tc.method, tc.path); got != tc.want {
			t.Fatalf("IsAgentEndpoint(%q, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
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

func TestAgentIDFromPath(t *testing.T) {
	cases := map[string]struct {
		id uint64
		ok bool
	}{
		"/api/v1/agents/42/heartbeat":                {42, true},
		"/api/v1/agents/42/repository-configs":       {42, true},
		"/api/v1/agents/42/repository-configs/7/ack": {42, true},
		"/api/v1/agents/register":                    {0, false},
		"/api/v1/agents/0/heartbeat":                 {0, false},
		"/api/v1/agents/abc/heartbeat":               {0, false},
		"/api/v1/projects/1/repositories":            {0, false},
	}
	for path, want := range cases {
		id, ok := AgentIDFromPath(path)
		if id != want.id || ok != want.ok {
			t.Fatalf("AgentIDFromPath(%q) = %d,%v want %d,%v", path, id, ok, want.id, want.ok)
		}
	}
}
