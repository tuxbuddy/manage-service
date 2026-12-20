package legacymetrics

import (
	"context"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestCountTRPC：服务/方法/传输形态三标签各自独立计数。
// TestParityMiddleware：匹配路由的请求按 FullPath + 状态码计数，
// 未匹配路由（FullPath 空）不计，避免垃圾路径制造无限序列。
func TestParityMiddleware(t *testing.T) {
	h := server.New()
	route := "/api/v1/agents/:agent_id/metrics"
	h.POST(route, ParityMiddleware(), func(ctx context.Context, c *app.RequestContext) {
		c.String(200, "ok")
	})
	h.POST("/api/v1/agents/:agent_id/other", ParityMiddleware(), func(ctx context.Context, c *app.RequestContext) {
		c.String(403, "forbidden")
	})

	templateBefore := testutil.ToFloat64(ParityHTTP.WithLabelValues(route, "200"))
	ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/agents/42/metrics", nil)
	if got := testutil.ToFloat64(ParityHTTP.WithLabelValues(route, "200")); got != templateBefore+1 {
		t.Fatalf("route 200 counter = %v, want %v", got, templateBefore+1)
	}

	// 未注册路径不计数（不新增序列）。
	unmatchedSeriesBefore := testutil.CollectAndCount(ParityHTTP)
	ut.PerformRequest(h.Engine, http.MethodPost, "/nope/not/here", nil)
	if got := testutil.CollectAndCount(ParityHTTP); got != unmatchedSeriesBefore {
		t.Fatalf("unmatched request added series: %d -> %d", unmatchedSeriesBefore, got)
	}

	forbiddenBefore := testutil.ToFloat64(ParityHTTP.WithLabelValues("/api/v1/agents/:agent_id/other", "403"))
	ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/agents/42/other", nil)
	if got := testutil.ToFloat64(ParityHTTP.WithLabelValues("/api/v1/agents/:agent_id/other", "403")); got != forbiddenBefore+1 {
		t.Fatalf("route 403 counter = %v, want %v", got, forbiddenBefore+1)
	}
}
