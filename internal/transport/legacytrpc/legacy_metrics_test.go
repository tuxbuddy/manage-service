package legacytrpc

import (
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tuxbuddy/manage-service/internal/transport/legacymetrics"
)

// TestLegacyTRPCEntryCounted：旧 tRPC JSON HTTP 入口按服务/方法计数（issue #5
// 验收第 2 条——每个旧入口有调用量指标）。
func TestLegacyTRPCEntryCounted(t *testing.T) {
	useBackend(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})

	const (
		service = "/trpc.manage.repositorynode.RepositoryNodeInternalService"
		method  = "HeartbeatNode"
	)
	before := testutil.ToFloat64(legacymetrics.TRPCRequests.WithLabelValues(service, method, legacymetrics.TransportJSONHTTP))
	out := callLegacy(t, service+"/"+method,
		`{"storage_node_id":"9","worker_version":"v1.2.3"}`,
		ut.Header{Key: "X-Repository-Node-Token", Value: "node-secret"})
	if numberValue(out["code"]) != 0 {
		t.Fatalf("code = %v", out["code"])
	}
	if got := testutil.ToFloat64(legacymetrics.TRPCRequests.WithLabelValues(service, method, legacymetrics.TransportJSONHTTP)); got != before+1 {
		t.Fatalf("trpc entry counter = %v, want %v", got, before+1)
	}
}

// TestLegacyTRPCUnimplementedCountedWithFixedLabel：未实现方法的调用也计数，
// 但方法名不进 label（用户输入做 label 会撑爆序列），统一记 unimplemented。
func TestLegacyTRPCUnimplementedCountedWithFixedLabel(t *testing.T) {
	const service = "/trpc.manage.repository.RepositoryService"
	before := testutil.ToFloat64(legacymetrics.TRPCRequests.WithLabelValues(service, "unimplemented", legacymetrics.TransportJSONHTTP))
	out := callLegacy(t, service+"/TotallyMadeUpMethod_"+t.Name(), `{}`)
	if out["success"] != false || numberValue(out["return_code"]) == 0 {
		t.Fatalf("out = %v", out)
	}
	if got := testutil.ToFloat64(legacymetrics.TRPCRequests.WithLabelValues(service, "unimplemented", legacymetrics.TransportJSONHTTP)); got != before+1 {
		t.Fatalf("unimplemented counter = %v, want %v", got, before+1)
	}
}

// TestLegacyTRPCDeprecationHeaders：旧入口响应携带弃用提示头（issue #5
// 建议方案 3——在响应头/协议层携带废弃提示）。
func TestLegacyTRPCDeprecationHeaders(t *testing.T) {
	h := server.New()
	Register(h)
	rec := ut.PerformRequest(h.Engine, http.MethodPost,
		"/trpc.manage.repository.RepositoryService/NoSuchMethod",
		&ut.Body{Body: strings.NewReader(`{}`), Len: 2},
		[]ut.Header{{Key: "Content-Type", Value: "application/json"}}...)
	if got := rec.Header().Get("Deprecation"); got != "true" {
		t.Fatalf("Deprecation header = %q, want true", got)
	}
	if got := rec.Header().Get("Warning"); !strings.Contains(got, "deprecated") {
		t.Fatalf("Warning header = %q", got)
	}
}
