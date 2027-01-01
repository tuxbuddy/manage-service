// probes_test.go：平台统一运维接口 /healthz、/readyz、/version、/status 必须公开。
package routeinv

import "testing"

func TestProbeRoutesPublic(t *testing.T) {
	inv, err := Collect()
	if err != nil {
		t.Fatalf("采集路由清单失败: %v", err)
	}

	probes := []string{"/healthz", "/readyz", "/version", "/status"}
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
			t.Errorf("GET %s 未注册（探针缺失）", path)
		}
	}
}
