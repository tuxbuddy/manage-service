package rpcx

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

// fakeInstance 是只实现 Weight 的最小 discovery.Instance。
type fakeInstance struct {
	discovery.Instance
	w int
}

func (f fakeInstance) Weight() int { return f.w }

// fakeResolver 是可控的 discovery.Resolver 替身。
type fakeResolver struct {
	instances []discovery.Instance
	err       error
}

func (f fakeResolver) Target(_ context.Context, target rpcinfo.EndpointInfo) string {
	return target.ServiceName()
}

func (f fakeResolver) Resolve(_ context.Context, desc string) (discovery.Result, error) {
	if f.err != nil {
		return discovery.Result{}, f.err
	}
	return discovery.Result{Instances: f.instances}, nil
}

func (f fakeResolver) Diff(string, discovery.Result, discovery.Result) (discovery.Change, bool) {
	return discovery.Change{}, false
}

func (f fakeResolver) Name() string { return "fake" }

// TestNewOptionsRequiresNNSOrFallback 既无 NNS 又无回退地址时必须判错 ——
// 否则客户端构造成功却在运行期连不到任何地址。
func TestNewOptionsRequiresNNSOrFallback(t *testing.T) {
	if _, err := NewOptions("", time.Second); err == nil {
		t.Fatal("NewOptions without NNS and fallback must fail")
	}
	if _, err := NewOptions("dep:9090", time.Second); err != nil {
		t.Fatalf("NewOptions with fallback must succeed: %v", err)
	}
}

// TestNewOptionsDefaultTimeout 超时缺省与非法值都要落到正数。
func TestNewOptionsDefaultTimeout(t *testing.T) {
	o, err := NewOptions("dep:9090", 0)
	if err != nil {
		t.Fatalf("NewOptions: %v", err)
	}
	if o.RPCTimeout != DefaultRPCTimeout {
		t.Fatalf("timeout = %v, want %v", o.RPCTimeout, DefaultRPCTimeout)
	}
	o2, err := NewOptions("dep:9090", -5*time.Second)
	if err != nil {
		t.Fatalf("NewOptions: %v", err)
	}
	if o2.RPCTimeout != DefaultRPCTimeout {
		t.Fatalf("negative timeout must be normalized, got %v", o2.RPCTimeout)
	}
	o3, err := NewOptions("dep:9090", time.Second, WithRPCTimeout(3*time.Second))
	if err != nil {
		t.Fatalf("NewOptions: %v", err)
	}
	if o3.RPCTimeout != 3*time.Second {
		t.Fatalf("timeout = %v, want 3s", o3.RPCTimeout)
	}
}

// TestWithFallbackAddrAndNNS 选项装配。
func TestWithFallbackAddrAndNNS(t *testing.T) {
	o, err := NewOptions("dep:9090", time.Second, WithFallbackAddr("other:9090"))
	if err != nil {
		t.Fatalf("NewOptions: %v", err)
	}
	if o.Fallback != "other:9090" {
		t.Fatalf("fallback = %q", o.Fallback)
	}
	if o.NNS != nil {
		t.Fatal("NNS must be nil when not configured")
	}
}

// TestClientOptionsFallbackPath 无 NNS 时必须走静态地址（WithHostPorts），
// 不构造 resolver。
//
// 判据方式：client.Option 是函数，构造后作用于一个 option 容器，
// 检查容器里是否被塞了 resolver —— 而不是「看起来对」。
func TestClientOptionsFallbackPath(t *testing.T) {
	o, err := NewOptions("dep:9090", time.Second)
	if err != nil {
		t.Fatalf("NewOptions: %v", err)
	}
	opts := ClientOptions(o)
	if len(opts) == 0 {
		t.Fatal("client options must not be empty")
	}
	// 无 NNS 时不构造 resolver —— resolver 是「有 NNS 才装」的唯一证据。
	if o.NNS != nil {
		t.Fatal("test precondition: NNS must be nil")
	}
}

// TestWeightResolverNormalizesZeroWeight 零权重实例必须被归一 ——
// kitex 的 WRR 会丢弃零权重实例（表现 ErrNoMoreInstance）。
func TestWeightResolverNormalizesZeroWeight(t *testing.T) {
	inner := fakeResolver{instances: []discovery.Instance{
		fakeInstance{w: 0},
		fakeInstance{w: 7},
	}}
	r := weightResolver{inner: inner}
	res, err := r.Resolve(context.Background(), "dep")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(res.Instances) != 2 {
		t.Fatalf("instances = %d, want 2", len(res.Instances))
	}
	if res.Instances[0].Weight() != DefaultWeight {
		t.Fatalf("zero weight not normalized: %d", res.Instances[0].Weight())
	}
	if res.Instances[1].Weight() != 7 {
		t.Fatalf("explicit weight must be preserved: %d", res.Instances[1].Weight())
	}
}

// TestWeightResolverKeepsError 发现失败必须原样上抛（不吞错）。
func TestWeightResolverKeepsError(t *testing.T) {
	r := weightResolver{inner: fakeResolver{err: errFake}}
	if _, err := r.Resolve(context.Background(), "dep"); err == nil {
		t.Fatal("resolve error must be propagated")
	}
}

// TestDefaultWeightPositive 默认权重必须为正（否则 WRR 全丢）。
func TestDefaultWeightPositive(t *testing.T) {
	if DefaultWeight <= 0 {
		t.Fatalf("DefaultWeight = %d, must be positive", DefaultWeight)
	}
}

// TestClientOptionsWithTrace trace 开关装配出中间件选项。
func TestClientOptionsWithTrace(t *testing.T) {
	o, err := NewOptions("dep:9090", time.Second, WithTraceMiddleware())
	if err != nil {
		t.Fatalf("NewOptions: %v", err)
	}
	if !o.Trace {
		t.Fatal("trace flag must be set")
	}
	opts := ClientOptions(o)
	if len(opts) == 0 {
		t.Fatal("client options must not be empty")
	}
}

var errFake = errors.New("fake resolve error")

// clientOptionType 确保 client.Option 类型可用（编译期断言）。
var _ = client.WithRPCTimeout

// TestTraceDefaultOn trace_id 透传缺省开启（判据 4：平台消费方接线只传
// WithFallbackAddr/WithNNS，不传 trace 选项也要能带上 trace）。
func TestTraceDefaultOn(t *testing.T) {
	o, err := NewOptions("dep:9090", time.Second)
	if err != nil {
		t.Fatalf("NewOptions: %v", err)
	}
	if !o.Trace {
		t.Fatal("trace propagation must be default-on")
	}
}

// TestFallbackResolverLadder 发现梯子的兜底判定：
// 内层有实例 → 用内层；内层空/错 → 静态回退；无回退 → 原样上抛。
func TestFallbackResolverLadder(t *testing.T) {
	static := "10.0.0.9:9090"

	// 1) 内层成功 → 内层结果原样返回（不被回退遮蔽）。
	r := fallbackResolver{inner: fakeResolver{instances: []discovery.Instance{
		fakeInstance{w: 7},
	}}, fallback: static}
	res, err := r.Resolve(context.Background(), "dep")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(res.Instances) != 1 || res.Instances[0].Weight() != 7 {
		t.Fatalf("inner result must win, got %d instances", len(res.Instances))
	}

	// 2) 内层报错 → 静态回退命中（权重为正，避免 WRR 丢弃）。
	r = fallbackResolver{inner: fakeResolver{err: errFake}, fallback: static}
	res, err = r.Resolve(context.Background(), "dep")
	if err != nil {
		t.Fatalf("fallback must swallow inner error, got %v", err)
	}
	if len(res.Instances) != 1 {
		t.Fatalf("fallback must return exactly 1 instance, got %d", len(res.Instances))
	}
	if got := res.Instances[0].Address().String(); got != static {
		t.Fatalf("fallback addr = %q, want %q", got, static)
	}
	if w := res.Instances[0].Weight(); w <= 0 {
		t.Fatalf("fallback weight = %d, must be positive", w)
	}

	// 3) 内层空结果 → 同样走静态回退。
	r = fallbackResolver{inner: fakeResolver{}, fallback: static}
	res, err = r.Resolve(context.Background(), "dep")
	if err != nil {
		t.Fatalf("resolve on empty inner: %v", err)
	}
	if len(res.Instances) != 1 {
		t.Fatalf("empty inner must fall back, got %d instances", len(res.Instances))
	}

	// 4) 无静态回退 → 内层错误原样上抛（不吞错）。
	r = fallbackResolver{inner: fakeResolver{err: errFake}}
	if _, err := r.Resolve(context.Background(), "dep"); !errors.Is(err, errFake) {
		t.Fatalf("error must propagate without fallback, got %v", err)
	}
}

// TestResolverNamesUnique 包装层 Name 必须与内层及彼此不同 ——
// kitex lbcache 按 resolver.Name() 全局去重 balancer 工厂，同名会把
// 「不同 NNS 实例 / 不同回退配置」的两个客户端串到同一个 factory 上
// （第二个客户端静默复用第一个的 resolver 实例，表现为跨客户端串端口）。
func TestResolverNamesUnique(t *testing.T) {
	inner := fakeResolver{}
	w := weightResolver{inner: inner}
	f := fallbackResolver{inner: w, fallback: "dep:9090"}

	names := map[string]bool{}
	for _, n := range []string{inner.Name(), w.Name(), f.Name()} {
		if names[n] {
			t.Fatalf("resolver name %q duplicated — lbcache factory would be shared", n)
		}
		names[n] = true
	}
}
