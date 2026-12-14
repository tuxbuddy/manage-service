package rpcx

import (
	"time"

	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi/manageservice"
)

// DiscoveryName RPC 实例的 NNS 发现名。
//
// NNS Endpoint 是单端口模型，RPC 实例走独立元数据，与 HTTP 发现名
// manage-service 分离（沿用平台口径：fuxi-*-rpc 与 fuxi-* 分离）。
const DiscoveryName = "manage-service-rpc"

// DefaultFallbackAddr 无 NNS 时的静态回退地址（k8s Service DNS；RPC 端口 9090）。
const DefaultFallbackAddr = "manage-service:9090"

// NewClient 构造 manage-service 对内 RPC 客户端。
//
// NNS 可用时经 nnskitex resolver 按 DiscoveryName 发现实例；
// 否则回退静态地址（fallback 缺省 DefaultFallbackAddr）。
//
// 通用逻辑（NNS 优先发现链、零权重归一、trace 透传、option 组装）见同包
// rpcx.go / trace.go —— 本文件只保留服务特有信息（发现名、静态回退地址、
// 被调方 kitex_gen 客户端类型）。
func NewClient(opts ...Option) (manageservice.Client, error) {
	o, err := NewOptions(DefaultFallbackAddr, 60*time.Second, opts...)
	if err != nil {
		return nil, err
	}
	return manageservice.NewClient(DiscoveryName, ClientOptions(o)...)
}
