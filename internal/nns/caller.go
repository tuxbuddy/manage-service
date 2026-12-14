// Package nns 提供按服务名发起出站 HTTP 调用的治理客户端（issue #35：
// 按服务名发现 + 熔断 + 换实例重试 + 多级降级）。
//
// # 治理链（多级降级）
//
//  1. 发现层（github.com/oekit/nns/client 内建降级链）：
//     短路静态 → mock → 新鲜缓存 → discoverer(singleflight) → 降级缓存 →
//     兜底静态。本包装配口径：
//     - NNS_ENABLED=true：注册中心优先、静态兜底（nns.WithStaticFallback，
//     生产形态——注册中心有健康实例时以注册中心为准，静态地址只在注册
//     中心冷启动/故障时兜底）；MockMode 下零 Nacos 连接；
//     - NNS_ENABLED=false（缺省）：无 provider，仅静态实例短路取值——
//     零 Nacos 依赖，等价于「静态端点配置」这一级降级。
//  2. 调用层（github.com/oekit/nns-endpoint 的 HTTP 端点工厂）：
//     per-service 熔断（oekit concurrency/breaker，**4xx 不计熔断失败**、
//     5xx/网络错误计失败）+ 幂等方法换实例重试（ServiceBasic.Retry 钳在
//     [0,10]，429/503 带 Retry-After 时按建议退避、上界 30s）。
//  3. 全链路失败：无实例 → registry.ErrNoInstances；熔断打开 →
//     endpoint.ErrCircuitOpen（与 httpx/breaker 同一 sentinel，errors.Is
//     判定）；未配置 → ErrNotConfigured。均结构化上抛，调用方按错误面
//     映射自己的降级/文案。
//
// # 默认关（零行为变化）
//
// conf.NNSConfig 零值（NNS_ENABLED=false 且无 NNS_STATIC_INSTANCES）时，
// New 不建立任何连接；Do 返回 ErrNotConfigured。进程行为与接入前一致。
//
// # 与 internal/pkg/upstream 的熔断口径统一
//
// 两条出站路径共用 oekit concurrency/breaker 同一熔断引擎与同一「4xx 不计
// 失败」判据（上游 upstream.Call 的 DoWithAcceptable 谓词 = 本端点工厂的
// breakerSuccessful 口径）：调用方参数错误与对端健康无关。判定熔断一律
// errors.Is(err, endpoint.ErrCircuitOpen)——upstream 路径的 ErrCircuitOpen
// 与本路径是同一 sentinel。
//
// # 用法
//
// caller, err := nns.New(cfg.NNS) // cfg.NNS 零值 = 默认关
// if err != nil { ... }
// defer caller.Close(ctx)
// var out map[string]any
//
//	_, err = caller.Do(ctx, "ai-service", endpoint.HTTPRequest{
//	    Method: http.MethodGet, Path: "/healthz", Result: &out, Timeout: 3 * time.Second,
//	})
//
// Kitex 出站（RPC 面）走 rpcx 包（nnskitex resolver，同一条发现降级链）；
// 本包只负责 HTTP 出站。两者的 ServiceClient 可互换：caller.ServiceClient()
// 可直接喂给 rpcx.WithNNS，注册面/调用面共用一个连接。
//
// 依赖隔离纪律：nacos-sdk-go v2 只经嵌套模块（nns/nacos、registry/nacos）
// 进入，本包不直接 import SDK。
package nns

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/httpx/loadbalance"
	nnsroot "github.com/oekit/nns"
	endpoint "github.com/oekit/nns-endpoint"
	nnsclient "github.com/oekit/nns/client"
	nnsnacos "github.com/oekit/nns/nacos"
	"github.com/oekit/registry"
	nacospkg "github.com/oekit/registry/nacos"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// ErrNotConfigured 调用面未配置：NNS 未启用且无静态实例（默认零值形态）。
// 与「配了但发现不到实例」（registry.ErrNoInstances）区分，便于排障
// 「忘了开 NNS」vs「NNS 里没这个服务」。
var ErrNotConfigured = errors.New("nns: service call not configured (NNS_ENABLED=false 且无 NNS_STATIC_INSTANCES)")

// IsCircuitOpen 判定熔断打开（open/half-open 拒绝）。endpoint.ErrCircuitOpen
// 与 httpx/breaker 的 sentinel 同一，errors.Is 即可。
func IsCircuitOpen(err error) bool { return errors.Is(err, endpoint.ErrCircuitOpen) }

// IsNoInstances 判定「服务无可用实例」（发现层降级链走完仍为空）。
func IsNoInstances(err error) bool { return errors.Is(err, registry.ErrNoInstances) }

// Caller 按服务名发起出站 HTTP 调用的治理客户端（issue #35）。
// 零值不可用，经 New 构造；Close 释放端点工厂与（本包自建时的）NNS 连接。
type Caller struct {
	sc      *nnsclient.ServiceClient
	factory *endpoint.HTTPEndpointFactory
	// facade 是本包经 nnsnacos.New 自建的 NNS 门面（Enabled 路径），
	// Close 时释放 SDK 连接；注入 ServiceClient 或未启用时为 nil（不代管
	// 注入方的生命周期）。
	facade *nnsroot.NNSClient
	// configured 记录构造时是否存在任一发现源（provider / mock / 静态
	// 实例 / 注入的 ServiceClient）——为 false 时 Do 直接返回
	// ErrNotConfigured，不触达发现层。
	configured bool
}

// Option 构造选项。
type Option func(*options)

type options struct {
	sc          *nnsclient.ServiceClient
	selector    loadbalance.Selector
	breakerOpts []breaker.BreakerOption
}

// WithServiceClient 注入现成 ServiceClient（复用注册面已建连接，或测试
// 注入 fake 发现链）。注入后本包不代管其生命周期（Close 只释放端点工厂）。
func WithServiceClient(sc *nnsclient.ServiceClient) Option {
	return func(o *options) { o.sc = sc }
}

// WithSelector 覆盖实例选择策略（loadbalance.NewSelector：roundrobin /
// random / weighted / p2c）。缺省走端点工厂按服务治理配置回退 roundrobin。
func WithSelector(sel loadbalance.Selector) Option {
	return func(o *options) { o.selector = sel }
}

// WithBreakerOptions 定制熔断参数（如 breaker.WithConsecutiveFailures）。
// 与 internal/pkg/upstream 的 breaker 同一引擎——两处调参口径一致。
func WithBreakerOptions(opts ...breaker.BreakerOption) Option {
	return func(o *options) { o.breakerOpts = append(o.breakerOpts, opts...) }
}

// New 构造治理 Caller。
//
// 失败口径：NNS_ENABLED=true 但 NNS_SERVER_ADDR 为空 → fail-fast（避免
// 「以为在治理」的静默假活，与 #20 注册面同口径）。其余情况均成功构造，
// 未配置形态由 Do 返回 ErrNotConfigured。
func New(cfg conf.NNSConfig, opts ...Option) (*Caller, error) {
	o := &options{}
	for _, f := range opts {
		if f != nil {
			f(o)
		}
	}
	static := staticInstances(cfg)

	var (
		sc     *nnsclient.ServiceClient
		facade *nnsroot.NNSClient
	)
	switch {
	case o.sc != nil:
		sc = o.sc
	case cfg.Enabled:
		if strings.TrimSpace(cfg.ServerAddr) == "" {
			return nil, errors.New("nns: NNS_ENABLED=true 时必须设置 NNS_SERVER_ADDR")
		}
		facade = nnsnacos.New(nacospkg.Bootstrap{
			Addr:        cfg.ServerAddr,
			NamespaceId: cfg.Namespace,
			Group:       cfg.Group,
		}, nnsOptions(cfg, static)...)
		sc = facade.ServiceClient()
	default:
		// 未启用注册中心：零 Nacos 连接，仅静态实例短路（降级链第 2 级）。
		sc = nnsclient.New(clientOptions(cfg, static)...)
	}

	var fopts []endpoint.EndpointFactoryOption
	if o.selector != nil {
		fopts = append(fopts, endpoint.WithSelector(o.selector))
	}
	if len(o.breakerOpts) > 0 {
		fopts = append(fopts, endpoint.WithBreakerOptions(o.breakerOpts...))
	}

	return &Caller{
		sc:         sc,
		factory:    endpoint.NewHTTPEndpointFactory(sc, fopts...),
		facade:     facade,
		configured: cfg.Enabled || cfg.MockMode || len(static) > 0 || o.sc != nil,
	}, nil
}

// ServiceClient 返回底层 NNS ServiceClient，供本进程其它组件复用
// （如 rpcx.WithNNS 接线 Kitex resolver——注册面/调用面共用一条发现链）。
func (c *Caller) ServiceClient() *nnsclient.ServiceClient {
	if c == nil {
		return nil
	}
	return c.sc
}

// Do 按服务名发起一次治理 HTTP 调用（发现 → 熔断 → 换实例重试）。
//
// 返回值：成功为端点结果（HTTPRequest.Result 反序列化目标）；失败错误链
// 可用 IsCircuitOpen / IsNoInstances / errors.Is(err, ErrNotConfigured)
// 判定，服务名已包装进错误面。
func (c *Caller) Do(ctx context.Context, service string, req endpoint.HTTPRequest) (any, error) {
	if c == nil || c.factory == nil {
		return nil, ErrNotConfigured
	}
	if strings.TrimSpace(service) == "" {
		return nil, fmt.Errorf("nns: %w", nnsclient.ErrServiceNameRequired)
	}
	if !c.configured {
		return nil, fmt.Errorf("nns: call %s: %w", service, ErrNotConfigured)
	}
	ep, err := c.factory.MakeEndpoint(service)
	if err != nil {
		return nil, fmt.Errorf("nns: make endpoint %s: %w", service, err)
	}
	res, err := ep(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("nns: call %s: %w", service, err)
	}
	return res, nil
}

// Close 释放端点工厂与本包自建的 NNS 连接（注入的 ServiceClient 不代管）。
// 幂等可重复调用。
func (c *Caller) Close(ctx context.Context) error {
	if c == nil || c.factory == nil {
		return nil
	}
	err := c.factory.Close(ctx)
	if c.facade != nil {
		err = errors.Join(err, c.facade.Close(ctx))
	}
	return err
}

// staticInstances 把 conf.NNSConfig 的静态实例兜底转成 registry.Instance。
func staticInstances(cfg conf.NNSConfig) map[string][]registry.Instance {
	if len(cfg.StaticInstances) == 0 {
		return nil
	}
	out := make(map[string][]registry.Instance, len(cfg.StaticInstances))
	for name, list := range cfg.StaticInstances {
		insts := make([]registry.Instance, 0, len(list))
		for _, in := range list {
			insts = append(insts, registry.Instance{Service: name, IP: in.IP, Port: int(in.Port)})
		}
		if len(insts) > 0 {
			out[name] = insts
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// nnsOptions 是注册中心路径（NNS_ENABLED=true）的门面选项。
// 静态实例走 WithStaticFallback——**注册中心优先、静态兜底**（生产口径，
// 对齐 issue 判据「生产要显式声明注册中心优先」；oekit 库默认是静态优先，
// 本仓两处装配都显式翻到注册中心优先）。MockMode 下零 Nacos 连接。
func nnsOptions(cfg conf.NNSConfig, static map[string][]registry.Instance) []nnsroot.NNSOption {
	var opts []nnsroot.NNSOption
	if cfg.MockMode {
		opts = append(opts, nnsroot.WithMockMode(true))
	}
	for name, insts := range static {
		opts = append(opts, nnsroot.WithStaticFallback(name, insts))
	}
	return opts
}

// clientOptions 是无注册中心路径（NNS_ENABLED=false）的客户端选项：
// 静态实例走 WithStaticInstances 短路（没有注册中心可查，短路即终态），
// 本地开发可开 MockMode。
func clientOptions(cfg conf.NNSConfig, static map[string][]registry.Instance) []nnsclient.ClientOption {
	var opts []nnsclient.ClientOption
	if cfg.MockMode {
		opts = append(opts, nnsclient.WithMockMode(true))
	}
	for name, insts := range static {
		opts = append(opts, nnsclient.WithStaticInstances(name, insts))
	}
	return opts
}
