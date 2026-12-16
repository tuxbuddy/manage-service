// release_public_test.go 回归：自助升级公开只读白名单只覆盖清单与制品直链，
// 控制台状态接口 /api/v1/agent-releases/status 必须走控制台用户鉴权。
package bootstrap

import "testing"

func TestIsPublicReleaseRead(t *testing.T) {
	cases := []struct {
		method string
		path   string
		want   bool
	}{
		{"GET", "/api/v1/agent-releases/manifest", true},
		{"get", "/api/v1/agent-releases/manifest", true},
		{"POST", "/api/v1/agent-releases/manifest", false},
		{"GET", "/api/v1/agent-releases/artifacts/tuxbuddy-agent-linux-amd64", true},
		{"POST", "/api/v1/agent-releases/artifacts", false},
		{"GET", "/api/v1/agent-releases/artifacts", false},
		{"GET", "/api/v1/agent-releases/status", false},
		{"POST", "/api/v1/agent-releases/status", false},
		{"GET", "/api/v1/agent-releases/status/extra", false},
		{"GET", "/api/v1/agent-releases/manifest/extra", false},
	}
	for _, tc := range cases {
		if got := isPublicReleaseRead(tc.method, tc.path); got != tc.want {
			t.Errorf("isPublicReleaseRead(%q, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
