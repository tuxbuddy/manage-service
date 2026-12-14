// metrics_test.go issue #66：/metrics 抓取鉴权——未带凭据恒非 200、
// Bearer 令牌放行、其余路径不受影响。
package middleware

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// newMetricsEngine 装配 MetricsAuth + /metrics 与普通路由。
func newMetricsEngine(t *testing.T, token string) *server.Hertz {
	t.Helper()
	h := server.New()
	h.Use(MetricsAuth(token))
	echo := func(ctx context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "ok")
	}
	h.GET("/metrics", echo)
	h.GET("/ping", echo)
	return h
}

func metricsStatus(t *testing.T, h *server.Hertz, path, authHeader string) (int, []byte) {
	t.Helper()
	var opts []ut.Header
	if authHeader != "" {
		opts = append(opts, ut.Header{Key: "Authorization", Value: authHeader})
	}
	w := ut.PerformRequest(h.Engine, "GET", path, nil, opts...)
	return w.Result().StatusCode(), w.Result().Body()
}

// TestMetricsAuthDisabledByDefault 未配置 METRICS_TOKEN：任何请求非 200
// （issue #66 判据 4——NodePort 外泄面默认关闭），且为 JSON 信封。
func TestMetricsAuthDisabledByDefault(t *testing.T) {
	h := newMetricsEngine(t, "")
	for _, auth := range []string{"", "Bearer anything"} {
		status, body := metricsStatus(t, h, "/metrics", auth)
		if status == consts.StatusOK {
			t.Fatalf("auth=%q: /metrics must not be 200 when METRICS_TOKEN unset", auth)
		}
		if status != consts.StatusUnauthorized {
			t.Fatalf("auth=%q: status = %d, want 401", auth, status)
		}
		var env struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(body, &env); err != nil || env.Code != 1002 {
			t.Fatalf("body 不是 401 信封: %v %s", err, body)
		}
	}
}

// TestMetricsAuthBearer 配置令牌后：正确 Bearer 放行、错误/缺失 401。
func TestMetricsAuthBearer(t *testing.T) {
	h := newMetricsEngine(t, "s3cret-token")

	if status, _ := metricsStatus(t, h, "/metrics", "Bearer s3cret-token"); status != consts.StatusOK {
		t.Fatalf("valid token status = %d, want 200", status)
	}
	// 裸令牌（无 Bearer 前缀）同样放行（Prometheus 可配 credentials 直出）。
	if status, _ := metricsStatus(t, h, "/metrics", "s3cret-token"); status != consts.StatusOK {
		t.Fatalf("raw token status = %d, want 200", status)
	}
	for _, bad := range []string{"", "Bearer wrong", "Bearer s3cret-tokenX"} {
		status, body := metricsStatus(t, h, "/metrics", bad)
		if status != consts.StatusUnauthorized {
			t.Fatalf("auth=%q: status = %d, want 401 (body=%s)", bad, status, body)
		}
	}
}

// TestMetricsAuthScopedToMetrics 其余路径不受守门影响（/ping 免凭据）。
func TestMetricsAuthScopedToMetrics(t *testing.T) {
	h := newMetricsEngine(t, "s3cret-token")
	if status, _ := metricsStatus(t, h, "/ping", ""); status != consts.StatusOK {
		t.Fatalf("/ping status = %d, want 200", status)
	}
}
