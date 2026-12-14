// Package rpcx manage-service 对内 RPC 的客户端侧适配。
//
// 形状对齐 fuxi 平台各服务的 rpcx 包（被调服务出客户端包，通用逻辑只此一份）：
//   - DiscoveryName：NNS 发现名；
//   - DefaultFallbackAddr：无 NNS 时的静态回退地址；
//   - WithNNS / WithFallbackAddr / WithRPCTimeout：客户端构造选项；
//   - NewClient：按发现名构造 kitex 客户端。
//
// 纪律：本包是通用逻辑的唯一来源；服务侧不得再复制一份。
//
// ⚠️ 与平台共享库 fuxi_rpcx 的差异：本仓是**公开仓**，不可依赖私有仓
// git.enjoye.top/enjoydream/fuxi_rpcx（干净环境拉不到，goproxy.cn 也供不出）。
// 故通用逻辑在此以公开 oekit 件（nns / kitex / registry）自建，语义与平台对齐：
//   - NNS 优先的发现链（静态 → mock → 缓存 → discoverer → 降级缓存）；
//   - 零权重归一（NNS 无权重字段，而 kitex WRR 会丢弃零权重实例）；
//   - trace_id 跨 Kitex 边界透传（TTHeader 持久 metainfo）。
package rpcx

import (
	"context"
	"errors"
	"time"

	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	nnskitex "github.com/oekit/kitex/nns/kitex"
	kitexotel "github.com/oekit/kitex/observability/tracing/instrumentation/kitexotel"
	nnsclient "github.com/oekit/nns/client"
	"github.com/oekit/registry"
)

// DefaultRPCTimeout 默认 RPC 超时。
const DefaultRPCTimeout = 60 * time.Second

// DefaultConnectTimeout 默认连接超时。
const DefaultConnectTimeout = 2 * time.Second

// Options 客户端构造选项的聚合。
type Options struct {
	NNS        *nnsclient.ServiceClient
	Fallback   string
	RPCTimeout time.Duration
	Trace      bool
}

// Option 客户端构造选项。
type Option func(*Options)

// WithNNS 启用 NNS 服务发现（优先于静态回退；含 NNS 自身降级链）。
func WithNNS(sc *nnsclient.ServiceClient) Option {
	return func(o *Options) { o.NNS = sc }
}

// WithFallbackAddr 设置静态回退地址（NNS 缺失时使用）。
func WithFallbackAddr(addr string) Option {
	return func(o *Options) { o.Fallback = addr }
}

// WithRPCTimeout 覆盖 RPC 超时。
func WithRPCTimeout(d time.Duration) Option {
	return func(o *Options) { o.RPCTimeout = d }
}

// WithTraceMiddleware 启用 trace_id 跨 Kitex 边界透传。
func WithTraceMiddleware() Option {
	return func(o *Options) { o.Trace = true }
}

// NewOptions 汇总选项并校验：既无 NNS 又无回退地址时判错。
func NewOptions(defaultFallback string, defaultTimeout time.Duration, opts ...Option) (*Options, error) {
	o := &Options{Fallback: defaultFallback, RPCTimeout: defaultTimeout}
	if o.RPCTimeout <= 0 {
		o.RPCTimeout = DefaultRPCTimeout
	}
	for _, f := range opts {
		if f != nil {
			f(o)
		}
	}
	if o.NNS == nil && o.Fallback == "" {
		return nil, errors.New("rpcx: neither NNS service client nor fallback addr configured")
	}
	return o, nil
}

// DefaultWeight 发现实例的默认权重，引用 registry.DefaultInstanceWeight 单源。
//
// NNS Endpoint 模型没有权重字段，发现实例与未设权重的静态实例 weight 恒为 0，
// 而 kitex 负载均衡（WRR）会丢弃零权重实例（表现：ErrNoMoreInstance）——故在
// resolver 出口归一。
var DefaultWeight = int(registry.DefaultInstanceWeight)

// weightedInstance 包装 discovery.Instance，以权重兜底覆盖 Weight()。
type weightedInstance struct {
	discovery.Instance
	w int
}

func (wi weightedInstance) Weight() int { return wi.w }

// weightResolver 包装 nnskitex resolver：weight<=0 的实例统一给 DefaultWeight。
type weightResolver struct{ inner discovery.Resolver }

func (r weightResolver) Target(ctx context.Context, target rpcinfo.EndpointInfo) string {
	return r.inner.Target(ctx, target)
}

func (r weightResolver) Resolve(ctx context.Context, desc string) (discovery.Result, error) {
	res, err := r.inner.Resolve(ctx, desc)
	if err != nil {
		return res, err
	}
	for i, inst := range res.Instances {
		if inst.Weight() <= 0 {
			res.Instances[i] = weightedInstance{Instance: inst, w: DefaultWeight}
		}
	}
	return res, nil
}

func (r weightResolver) Diff(cacheKey string, prev, next discovery.Result) (discovery.Change, bool) {
	return r.inner.Diff(cacheKey, prev, next)
}

func (r weightResolver) Name() string { return r.inner.Name() }

// ClientOptions 组装 kitex client option：超时、连接超时、OTel trace 透传、
// 可选 trace_id 中间件，以及 NNS 优先 / 静态回退的发现配置。
func ClientOptions(o *Options) []client.Option {
	copts := []client.Option{
		client.WithRPCTimeout(o.RPCTimeout),
		client.WithConnectTimeout(DefaultConnectTimeout),
		// OTel trace 透传（TTHeader metainfo）——trace_id 持久头下发的必要条件。
		client.WithSuite(kitexotel.NewClientTracingSuite()),
	}
	if o.Trace {
		copts = append(copts, client.WithMiddleware(ClientTraceMiddleware()))
	}
	if o.NNS != nil {
		// NNS 优先：静态 → mock → 缓存 → discoverer(singleflight) → 降级缓存；
		// 权重归一见 weightResolver。
		copts = append(copts, client.WithResolver(weightResolver{nnskitex.NewResolver(o.NNS)}))
	} else if o.Fallback != "" {
		copts = append(copts, client.WithHostPorts(o.Fallback))
	}
	return copts
}
