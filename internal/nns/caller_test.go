package nns

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/httpx/loadbalance"
	endpoint "github.com/oekit/nns-endpoint"
	nnsclient "github.com/oekit/nns/client"
	"github.com/oekit/nns/metadata"
	"github.com/oekit/registry"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/rpcx"
)

// staticServer 起一个 httptest 服务并返回可注册进 NNS 的静态实例。
func staticServer(t *testing.T, handler http.Handler) (registry.Instance, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv.URL: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	return registry.Instance{IP: u.Hostname(), Port: port}, srv
}

// counter 是线程安全的命中计数（断言「哪台实例被打了」）。
type counter struct{ n atomic.Int64 }

func (c *counter) Inc()         { c.n.Add(1) }
func (c *counter) Count() int64 { return c.n.Load() }

// basic 是端点工厂的本地服务治理配置（无配置中心时 Retry/超时走这里）。
func basic(retry int) *metadata.ServiceBasic {
	return &metadata.ServiceBasic{
		ConnectionConfig: metadata.ConnectionConfig{ReadTimeout: 3000, Retry: retry},
	}
}

// 缺省零值 = 默认关：不连 Nacos，Do 返回结构化 ErrNotConfigured（issue #35
// 判据「默认关」）。
func TestNewDefaultOff(t *testing.T) {
	caller, err := New(conf.NNSConfig{})
	if err != nil {
		t.Fatalf("默认关时构造不应失败: %v", err)
	}
	defer caller.Close(context.Background())

	_, err = caller.Do(context.Background(), "any-service", endpoint.HTTPRequest{Method: http.MethodGet, Path: "/"})
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("默认关时 Do 应返回 ErrNotConfigured, got: %v", err)
	}
	if caller.ServiceClient() == nil {
		t.Fatal("默认关也应有 ServiceClient（供 rpcx 复用的统一接线口）")
	}
}

// NNS_ENABLED=true 但缺地址 → 构造期 fail-fast（避免「以为在治理」的假活）。
func TestNewFailsFastWithoutServerAddr(t *testing.T) {
	if _, err := New(conf.NNSConfig{Enabled: true}); err == nil {
		t.Fatal("缺 NNS_SERVER_ADDR 应 fail-fast")
	}
}

// errDiscoverer 模拟注册中心不可用（发现链失败）。
type errDiscoverer struct{ calls atomic.Int64 }

func (d *errDiscoverer) Discover(context.Context, string) ([]registry.Instance, error) {
	d.calls.Add(1)
	return nil, errors.New("nacos unavailable")
}
func (d *errDiscoverer) DiscoverAll(ctx context.Context, svc string) ([]registry.Instance, error) {
	return d.Discover(ctx, svc)
}

// 判据「发现失败 → 静态兜底」：discoverer 报错时发现链落到 WithStaticFallback
// 的静态实例，调用打到静态端点上（降级链第 1 级失败、第 2 级接住）。
func TestDiscoveryFailureFallsBackToStatic(t *testing.T) {
	var hits counter
	inst, _ := staticServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Inc()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))

	disc := &errDiscoverer{}
	sc := nnsclient.New(
		nnsclient.WithDiscoverer(disc),
		nnsclient.WithStaticFallback("svc-static", []registry.Instance{inst}),
	)
	caller, err := New(conf.NNSConfig{}, WithServiceClient(sc))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer caller.Close(context.Background())

	var out map[string]any
	if _, err := caller.Do(context.Background(), "svc-static", endpoint.HTTPRequest{
		Method: http.MethodGet, Path: "/x", Result: &out,
	}); err != nil {
		t.Fatalf("发现失败时应静态兜底成功, got: %v", err)
	}
	if disc.calls.Load() == 0 {
		t.Fatal("应先走注册中心发现（失败后才兜底）")
	}
	if hits.Count() != 1 {
		t.Fatalf("静态实例命中次数 = %d, want 1", hits.Count())
	}
	if out["ok"] != true {
		t.Fatalf("响应未反序列化进 Result: %v", out)
	}
}

// 判据「4xx 不计熔断」：连续失败阈值 3 的熔断器下，连续 10 次 4xx 调用
// 全部按业务错误返回，绝不出现 ErrCircuitOpen（调用方参数错误与对端健康
// 无关——与 internal/pkg/upstream 的 breaker 可接受判据同口径）。
func Test4xxDoesNotOpenBreaker(t *testing.T) {
	var hits counter
	inst, _ := staticServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Inc()
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	sc := nnsclient.New(
		nnsclient.WithMockMode(true),
		nnsclient.WithStaticInstances("svc-4xx", []registry.Instance{inst}),
		nnsclient.WithLocalServiceConfig("svc-4xx", basic(0)),
	)
	caller, err := New(conf.NNSConfig{}, WithServiceClient(sc),
		WithBreakerOptions(breaker.WithConsecutiveFailures(3)))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer caller.Close(context.Background())

	for i := 0; i < 10; i++ {
		_, err := caller.Do(context.Background(), "svc-4xx", endpoint.HTTPRequest{
			Method: http.MethodGet, Path: "/x",
		})
		if err == nil {
			t.Fatalf("第 %d 次调用应返回 4xx 错误", i+1)
		}
		if IsCircuitOpen(err) {
			t.Fatalf("第 %d 次调用被熔断（4xx 不应计入失败）: %v", i+1, err)
		}
	}
	if hits.Count() != 10 {
		t.Fatalf("4xx 应每次真实外呼, hits=%d", hits.Count())
	}
}

// 判据「换实例重试」：第一台实例持续 500，幂等 GET 在 Retry=1 下自动换到
// 第二台实例并成功（两台都被打到 = 重试确实跨了实例）。
//
// 实例顺序与轮询游标：roundrobin 首次 Select 取 (0+1)%2 = 下标 1，故把
// 故障实例放列表首位可让「首试必失败、重试必换机」确定成立。
func TestRetrySwitchesToNextInstance(t *testing.T) {
	var okHits, failHits counter
	okInst, _ := staticServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okHits.Inc()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	failInst, _ := staticServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failHits.Inc()
		http.Error(w, "boom", http.StatusInternalServerError)
	}))

	sc := nnsclient.New(
		nnsclient.WithMockMode(true),
		// 故障实例在前：RR 首试命中下标 1（fail），重试轮转到下标 0（ok）。
		nnsclient.WithStaticInstances("svc-retry", []registry.Instance{okInst, failInst}),
		nnsclient.WithLocalServiceConfig("svc-retry", basic(1)),
	)
	caller, err := New(conf.NNSConfig{}, WithServiceClient(sc),
		WithSelector(mustSelector(t, "roundrobin")))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer caller.Close(context.Background())

	var out map[string]any
	if _, err := caller.Do(context.Background(), "svc-retry", endpoint.HTTPRequest{
		Method: http.MethodGet, Path: "/x", Result: &out,
	}); err != nil {
		t.Fatalf("换实例重试后应成功, got: %v", err)
	}
	if failHits.Count() != 1 {
		t.Fatalf("首试应打到故障实例, failHits=%d", failHits.Count())
	}
	if okHits.Count() != 1 {
		t.Fatalf("重试应换到健康实例, okHits=%d", okHits.Count())
	}
	if out["ok"] != true {
		t.Fatalf("响应未反序列化进 Result: %v", out)
	}
}

// 熔断三态可用性：连续失败阈值 3 下，第 4 次调用被拒且可用 errors.Is
// 判定 endpoint.ErrCircuitOpen（issue 判据「open 态用 errors.Is 判定」）。
func TestCircuitOpensAfterConsecutive5xx(t *testing.T) {
	inst, _ := staticServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	sc := nnsclient.New(
		nnsclient.WithMockMode(true),
		nnsclient.WithStaticInstances("svc-5xx", []registry.Instance{inst}),
		nnsclient.WithLocalServiceConfig("svc-5xx", basic(0)),
	)
	caller, err := New(conf.NNSConfig{}, WithServiceClient(sc),
		WithBreakerOptions(breaker.WithConsecutiveFailures(3)))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer caller.Close(context.Background())

	for i := 0; i < 3; i++ {
		_, err := caller.Do(context.Background(), "svc-5xx", endpoint.HTTPRequest{
			Method: http.MethodGet, Path: "/x",
		})
		if err == nil || IsCircuitOpen(err) {
			t.Fatalf("第 %d 次应返回 5xx 错误而非熔断: %v", i+1, err)
		}
	}
	_, err = caller.Do(context.Background(), "svc-5xx", endpoint.HTTPRequest{
		Method: http.MethodGet, Path: "/x",
	})
	if !IsCircuitOpen(err) {
		t.Fatalf("第 4 次应被熔断拒绝, got: %v", err)
	}
}

// 「配了发现源但服务无实例」→ 结构化 registry.ErrNoInstances（与
// ErrNotConfigured 区分：配了没实例 vs 忘了配）。
func TestNoInstancesStructuredError(t *testing.T) {
	inst, _ := staticServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	sc := nnsclient.New(
		nnsclient.WithMockMode(true),
		nnsclient.WithStaticInstances("svc-a", []registry.Instance{inst}),
	)
	caller, err := New(conf.NNSConfig{}, WithServiceClient(sc))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer caller.Close(context.Background())

	_, err = caller.Do(context.Background(), "svc-unknown", endpoint.HTTPRequest{
		Method: http.MethodGet, Path: "/x",
	})
	if !IsNoInstances(err) {
		t.Fatalf("未知服务应返回 registry.ErrNoInstances, got: %v", err)
	}
}

// Close 后存量调用短路为 endpoint.ErrFactoryClosed（不触达底层客户端）。
func TestCloseThenDo(t *testing.T) {
	inst, _ := staticServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	sc := nnsclient.New(
		nnsclient.WithMockMode(true),
		nnsclient.WithStaticInstances("svc-c", []registry.Instance{inst}),
	)
	caller, err := New(conf.NNSConfig{}, WithServiceClient(sc))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if err := caller.Close(context.Background()); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	_, err = caller.Do(context.Background(), "svc-c", endpoint.HTTPRequest{Method: http.MethodGet, Path: "/x"})
	if !errors.Is(err, endpoint.ErrFactoryClosed) {
		t.Fatalf("Close 后应返回 ErrFactoryClosed, got: %v", err)
	}
	// Close 幂等
	if err := caller.Close(context.Background()); err != nil {
		t.Fatalf("重复 Close 应幂等: %v", err)
	}
}

// 接线口：ServiceClient 可直接喂给 rpcx.WithNNS（Kitex resolver 与 HTTP
// 调用面共用同一条发现降级链，issue #35 判据 2 的互换性）。
func TestServiceClientFeedsRPCx(t *testing.T) {
	caller, err := New(conf.NNSConfig{})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer caller.Close(context.Background())

	opts, err := rpcx.NewOptions("127.0.0.1:9090", 5*time.Second, rpcx.WithNNS(caller.ServiceClient()))
	if err != nil {
		t.Fatalf("rpcx 接线失败: %v", err)
	}
	if opts.NNS == nil {
		t.Fatal("rpcx.Options.NNS 未接上")
	}
}

// 空服务名 → 结构化错误（不触达发现层）。
func TestEmptyServiceName(t *testing.T) {
	caller, err := New(conf.NNSConfig{})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer caller.Close(context.Background())
	if _, err := caller.Do(context.Background(), " ", endpoint.HTTPRequest{Method: http.MethodGet}); err == nil {
		t.Fatal("空服务名应报错")
	}
}

func mustSelector(t *testing.T, name string) loadbalance.Selector {
	t.Helper()
	sel, err := loadbalance.NewSelector(name)
	if err != nil {
		t.Fatalf("new selector %s: %v", name, err)
	}
	return sel
}
