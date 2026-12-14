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

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	nnskitex "github.com/oekit/kitex/nns/kitex"
	kitexotel "github.com/oekit/kitex/observability/tracing/instrumentation/kitexotel"
	nnsclient "github.com/oekit/nns/client"
	"github.com/oekit/registry"
)

// APIKeyMetaKey 服务账号密钥的 TTHeader metainfo 键（issue #19 判据 4）。
//
// 对齐 #17 的 HTTP 约定：HTTP 面走 X-API-Key 头，RPC 面走同名 metadata
// （metainfo 键小写口径，与 x-trace-id 一致）。服务端校验中间件
// internal/transport/rpcserver 读同一键——单源，两端不得各写各的。
const APIKeyMetaKey = "x-api-key"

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
	// APIKey 服务账号密钥（msk_...，issue #17）：非空时逐调用注入
	// x-api-key metadata（见 [WithAPIKey]）。
	APIKey string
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

// WithTraceMiddleware 显式启用 trace_id 跨 Kitex 边界透传。
//
// 透传自 v2 起**缺省开启**（对齐平台 rpcx 形态：消费方接线只传
// WithFallbackAddr/WithNNS 也要能带上 trace——判据 4）。保留本选项仅为
// 调用点显式表意与向后兼容。
func WithTraceMiddleware() Option {
	return func(o *Options) { o.Trace = true }
}

// WithAPIKey 携带服务账号密钥（msk_...，issue #17）调用对内 RPC：
// 每次调用把密钥写进 x-api-key TTHeader metainfo（键见 [APIKeyMetaKey]），
// 由被调服务的 rpcserver 校验中间件比对同一服务账号库。
//
// 服务间调用纪律（issue #19 判据 4）：RPC 面只认服务账号，不复用人类 JWT。
// 未设置时调用不带身份——服务端按缺省拒绝业务方法（Ping 探活豁免）。
func WithAPIKey(key string) Option {
	return func(o *Options) { o.APIKey = key }
}

// apiKeyMiddleware 出站中间件：把服务账号密钥写进持久 metainfo。
// 空密钥原样放行（不写空值——空 metadata 等同未携带，服务端语义不变）。
func apiKeyMiddleware(key string) endpoint.Middleware {
	return func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp interface{}) error {
			if key != "" {
				ctx = metainfo.WithPersistentValue(ctx, APIKeyMetaKey, key)
			}
			return next(ctx, req, resp)
		}
	}
}

// NewOptions 汇总选项并校验：既无 NNS 又无回退地址时判错。
//
// Trace 缺省开启（见 [WithTraceMiddleware] 注释）。
func NewOptions(defaultFallback string, defaultTimeout time.Duration, opts ...Option) (*Options, error) {
	o := &Options{Fallback: defaultFallback, RPCTimeout: defaultTimeout, Trace: true}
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

// Name 带 #weight 后缀：kitex lbcache 的工厂缓存按 resolver.Name() 全局去重
// （进程内同名共享同一 factory 及其 resolver 实例）。透传内层名会让「包装层
// 不同、内层同名」的两个客户端错误共享第一个 factory——第二个客户端的
// NNS 实例与回退配置被静默忽略（跨测试/跨消费者串实例）。
func (r weightResolver) Name() string { return r.inner.Name() + "#weight" }

// fallbackResolver 是发现梯子的兜底层：内层发现（NNS）**空结果或报错**时
// 回退到静态地址（FallbackAddr），保证「发现挂了还能按配置地址直连」。
//
// 梯子顺序（自上而下逐级降级，命中即止）：
//  1. 内层发现成功且有实例 → 用内层结果（权重已由 weightResolver 归一）；
//  2. 内层空/错 → 静态回退地址（Fallback 非空时）；
//  3. 无静态回退 → 原样上抛内层错误 / 空结果（由 kitex 报 no more instance）。
//
// 静态实例 weight 用 [DefaultWeight]（>0），避免 WRR 丢弃。
type fallbackResolver struct {
	inner    discovery.Resolver
	fallback string // host:port 静态回退地址（空 = 无第 2 级）
}

func (r fallbackResolver) Target(ctx context.Context, target rpcinfo.EndpointInfo) string {
	return r.inner.Target(ctx, target)
}

func (r fallbackResolver) Resolve(ctx context.Context, desc string) (discovery.Result, error) {
	res, err := r.inner.Resolve(ctx, desc)
	if err == nil && len(res.Instances) > 0 {
		return res, nil
	}
	if r.fallback != "" {
		return discovery.Result{
			Instances: []discovery.Instance{
				discovery.NewInstance("tcp", r.fallback, DefaultWeight, nil),
			},
		}, nil
	}
	return res, err
}

func (r fallbackResolver) Diff(cacheKey string, prev, next discovery.Result) (discovery.Change, bool) {
	return r.inner.Diff(cacheKey, prev, next)
}

// Name 带 #fallback 后缀——理由同 [weightResolver.Name]：lbcache 全局工厂
// 按 Name 去重，包装层必须与内层及彼此区分，否则回退配置互相串。
func (r fallbackResolver) Name() string { return r.inner.Name() + "#fallback" }

// ClientOptions 组装 kitex client option：超时、连接超时、OTel trace 透传、
// trace_id 中间件（缺省开）、服务账号密钥注入（配了 WithAPIKey 时），
// 以及发现梯子（NNS 发现 → 静态回退 → 静态直连）。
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
	if o.APIKey != "" {
		copts = append(copts, client.WithMiddleware(apiKeyMiddleware(o.APIKey)))
	}
	switch {
	case o.NNS != nil && o.Fallback != "":
		// 发现梯子：NNS 发现（静态 → mock → 缓存 → discoverer → 降级缓存）
		// 空/错再兜底静态地址；权重归一见 weightResolver。
		copts = append(copts, client.WithResolver(fallbackResolver{
			inner:    weightResolver{nnskitex.NewResolver(o.NNS)},
			fallback: o.Fallback,
		}))
	case o.NNS != nil:
		copts = append(copts, client.WithResolver(weightResolver{nnskitex.NewResolver(o.NNS)}))
	case o.Fallback != "":
		copts = append(copts, client.WithHostPorts(o.Fallback))
	}
	return copts
}
