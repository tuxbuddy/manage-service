// probes_test.go issue #77 期望 3：常见探针路径统一公开（同 /health 口径）。
//
// 此前 /health 免凭据、/healthz 与 /readyz 未注册（无凭据 401 / 带令牌 404），
// 运维按常见探针名配置会误判服务不可用。这里钉住：注册齐全 + 清单标注
// public——清单漂移或 RequireAuth skip 回退都会判红。
package routeinv

import "testing"

func TestProbeRoutesPublic(t *testing.T) {
	inv, err := Collect()
	if err != nil {
		t.Fatalf("采集路由清单失败: %v", err)
	}

	probes := []string{"/ping", "/health", "/healthz", "/ready", "/readyz", "/buildVersion"}
	for _, path := range probes {
		var found bool
		for _, r := range inv.Routes {
			if r.Path != path || r.Method != "GET" {
				continue
			}
			found = true
			if r.Auth != AuthPublic {
				t.Errorf("GET %s: auth = %q, want %q（探针必须免凭据）",
					path, r.Auth, AuthPublic)
			}
		}
		if !found {
			t.Errorf("GET %s 未注册（探针别名缺失，issue #77）", path)
		}
	}
}
