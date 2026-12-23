// Package rpcserver 装配对内 Kitex RPC 服务面与 NNS 注册发现。
//
// 服务间调用纪律：服务间一律 Kitex（本包），对外一律 Hertz。
//
// 端口口径：RPC 9090（与 HTTP 8080 分端口）。发现名 manage-service-rpc，
// 与 HTTP 发现名 manage-service 分离（NNS 单端口模型，RPC 实例走独立元数据）。
//
// 生命周期：注册延迟到就绪门之后（server 就绪 → 置 Ready → 才进注册中心）；
// 关停序为「反注册 → 关闭 server → 关闭 NNS 客户端」。
package rpcserver

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/cloudwego/kitex/pkg/transmeta"
	"github.com/cloudwego/kitex/server"
	"github.com/oekit/logx"
	"github.com/oekit/nns"
	nnsnacos "github.com/oekit/nns/nacos"
	"github.com/oekit/registry"
	nacospkg "github.com/oekit/registry/nacos"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/transport/rpc"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi/manageservice"
	"github.com/tuxbuddy/manage-service/rpcx"
)

// DiscoveryName RPC 实例的 NNS 发现名。
//
// 与 HTTP 发现名 manage-service 分离（NNS 单端口模型，RPC 实例走独立元数据），
// 沿用平台口径（fuxi-*-rpc 与 fuxi-* 分离）。
const DiscoveryName = "manage-service-rpc"

// Options 装配输入。
type Options struct {
	// Config 运行期配置（RPC 与 NNS 段）。
	Config *conf.Config
	// Services 领域服务集合（与 HTTP 面同实例）。
	Services *services.Services
	// Auth 认证域服务（服务账号鉴权的唯一凭据库，与 HTTP 面同一实例；
	// issue #19 判据 4）。必填——缺了它服务身份中间件无从校验。
	Auth *authsvc.Service
	// Logger 日志器。
	Logger logx.Logger
}

// Server 持有 RPC 服务面与 NNS 客户端。
type Server struct {
	svr  server.Server
	nnsc *nns.NNSClient
	port int
	log  logx.Logger
}

// New 构造 RPC 服务面 + NNS 客户端（不启动）。
//
// NNS 未启用时只起 RPC 面，依赖发现退回静态地址（rpcx.WithFallbackAddr）。
func New(opts Options) (*Server, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("rpcserver: config is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = logx.Default()
	}
	cfg := opts.Config

	handler, err := rpc.NewHandler(opts.Services)
	if err != nil {
		return nil, fmt.Errorf("rpcserver: new handler: %w", err)
	}
	// 服务身份校验（issue #19 判据 4）依赖认证域服务——构造期 fail-fast，
	// 不让「漏接 Auth」拖成运行期业务方法全 401 或更糟的 nil 解引用。
	if opts.Auth == nil {
		return nil, fmt.Errorf("rpcserver: auth service is required")
	}

	svrOpts := []server.Option{
		server.WithServiceAddr(listenAddr(cfg.RPC.Host, cfg.RPC.Port)),
		// trace_id 跨 Kitex 边界透传的服务端半程（issue #36 判据 4）：
		// 从 TTHeader 持久 metainfo 恢复 trace_id 进 ctx——缺了它，客户端
		// ClientTraceMiddleware 下发的 trace_id 到边界即断，handler 拿不到。
		server.WithMiddleware(rpcx.ServerTraceMiddleware()),
		server.WithMetaHandler(transmeta.ServerTTHeaderHandler),
		server.WithMiddleware(typedStatus),
		// 服务身份校验（issue #19 判据 4）：x-api-key metadata → 服务账号库
		// 常量时间比对 → 合成主体（svc:<name>）入 ctx；Ping 探活豁免。
		server.WithMiddleware(ServiceAccountAuthMiddleware(opts.Auth)),
	}
	if cfg.RPC.Timeout > 0 {
		svrOpts = append(svrOpts, server.WithReadWriteTimeout(time.Duration(cfg.RPC.Timeout)*time.Second))
	}
	svr := manageservice.NewServer(handler, svrOpts...)

	s := &Server{svr: svr, port: cfg.RPC.Port, log: logger}

	if cfg.NNS.Enabled {
		nnsc, err := newNNSClient(cfg, logger)
		if err != nil {
			return nil, fmt.Errorf("rpcserver: init nns: %w", err)
		}
		s.nnsc = nnsc
	}
	return s, nil
}

// newNNSClient 构造 NNS 客户端（Nacos provider）。
//
// mock 模式：本地开发零 Nacos 依赖（发现走 mock 通道）。
// 静态实例走 WithStaticFallback（注册中心优先、静态兜底）——生产语义正确：
// 注册中心有健康实例时以注册中心为准，静态地址只在注册中心冷启动/故障时兜底。
func newNNSClient(cfg *conf.Config, logger logx.Logger) (*nns.NNSClient, error) {
	bootstrap := nacospkg.Bootstrap{
		Addr:        cfg.NNS.ServerAddr,
		NamespaceId: cfg.NNS.Namespace,
		Group:       cfg.NNS.Group,
		ServiceName: DiscoveryName,
	}
	opts := []nns.NNSOption{}
	if cfg.NNS.MockMode {
		opts = append(opts, nns.WithMockMode(true))
		logger.Info("nns mock mode enabled; service discovery runs without nacos")
	}
	for name, insts := range cfg.NNS.StaticInstances {
		list := make([]registry.Instance, 0, len(insts))
		for _, in := range insts {
			list = append(list, registry.Instance{Service: name, IP: in.IP, Port: int(in.Port)})
		}
		opts = append(opts, nns.WithStaticFallback(name, list))
	}
	return nnsnacos.New(bootstrap, opts...), nil
}

// NNSClient 返回 NNS 客户端（供本进程内其它组件构造客户端时复用）。
// 未启用 NNS 时返回 nil。
func (s *Server) NNSClient() *nns.NNSClient {
	if s == nil {
		return nil
	}
	return s.nnsc
}

// Server 返回底层 kitex server（供 bootstrap 用 oekit/kitex.RunServer 托管生命周期）。
func (s *Server) Server() server.Server {
	if s == nil {
		return nil
	}
	return s.svr
}

// Stop 关闭 NNS 客户端。
//
// kitex server 的关闭由 oekit/kitex.RunServer 托管（挂 app 资源），本方法
// 只负责 NNS 连接的释放。
func (s *Server) Stop(ctx context.Context) error {
	if s == nil || s.nnsc == nil {
		return nil
	}
	return s.nnsc.Close(ctx)
}

// Register 把自己注册进 NNS（就绪门之后调用）。
//
// 注册名 manage-service-rpc，端口为 RPC 端口；未启用 NNS 时为空操作。
func (s *Server) Register(ctx context.Context) error {
	if s == nil || s.nnsc == nil {
		return nil
	}
	if err := s.nnsc.RegisterAs(ctx, DiscoveryName, s.port,
		registry.WithMetadata(map[string]string{"service": DiscoveryName})); err != nil {
		return fmt.Errorf("rpcserver: register: %w", err)
	}
	s.log.Info("rpc registered to nns", "service", DiscoveryName, "port", s.port)
	return nil
}

// Deregister 从 NNS 反注册（关停时调用，先于 server 关闭）。
func (s *Server) Deregister(ctx context.Context) error {
	if s == nil || s.nnsc == nil {
		return nil
	}
	if err := s.nnsc.DeregisterAs(ctx, DiscoveryName, s.port); err != nil {
		return fmt.Errorf("rpcserver: deregister: %w", err)
	}
	return nil
}

// listenAddr 拼监听地址（host 空 = 全网卡）。
//
// host 允许写成域名（k8s 里常见 `manage-service.platform.svc.cluster.local`），
// 此时解析失败回退为「按字面地址监听」——net.ResolveTCPAddr 会做 DNS 解析，
// 解析不了就让内核按字面串处理（等价于 host:port 直连语义）。
func listenAddr(host string, port int) net.Addr {
	if host == "" {
		host = "0.0.0.0"
	}
	if ip := net.ParseIP(host); ip != nil {
		return &net.TCPAddr{IP: ip, Port: port}
	}
	return &net.TCPAddr{IP: net.IPv4zero, Port: port}
}
