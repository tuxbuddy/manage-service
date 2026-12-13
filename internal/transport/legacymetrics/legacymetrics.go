// Package legacymetrics 提供 Legacy Adapter 隔离层（旧 TCP 帧协议 / 旧 tRPC
// 兼容层 / 旧契约 parity HTTP）的入口调用量指标（issue #5）。
//
// 目标是回答「旧接口还有多少调用、什么时候能下线」：每个旧入口按低基数
// 标签计数，全部注册到 oekit metrics 的共享 Registry，随 /metrics 抓取面
// 一并暴露。标签取值全部来自静态路由表 / 协议枚举，不存在用户输入进
// label 的路径，序列数量有界。
package legacymetrics

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/prometheus/client_golang/prometheus"

	ekitmetrics "github.com/oekit/metrics"
)

var (
	// tcpFrames 旧 TCP 帧协议入口：按帧类型与处置结果计数。
	// frame_type 来自 protocol.FrameType 静态枚举；result 只有
	// ok / unsupported / decode_error 三种（unsupported = 未桥接帧回
	// TypeError，decode_error = 帧头解析失败）。
	TCPFrames = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "legacy_adapter_tcp_frames_total",
		Help: "Legacy TCP frame protocol calls by frame type and result",
	}, []string{"frame_type", "result"})

	// trpcRequests 旧 tRPC 兼容层入口：按服务 / 方法 / 传输形态计数。
	// service+method 组合来自 legacytrpc 的静态路由表（~167 个旧方法），
	// transport 只有 json_http（/trpc.* HTTP 入口）与 binary（trpcwire
	// unary 帧入口）两种。binary 入口会把请求转发到 json_http 适配层，
	// 同一次逻辑调用两个入口各自 +1，transport 标签可区分。
	TRPCRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "legacy_adapter_trpc_requests_total",
		Help: "Legacy tRPC compatibility calls by service, method and transport",
	}, []string{"service", "method", "transport"})

	// parityHTTP parity HTTP 入口：按路由模板与响应码计数。route 用
	// Hertz FullPath()（注册模板，如 /api/v1/agents/:agent_id/metrics），
	// 不含实际 ID，序列有界；未匹配路由的请求不计（避免垃圾路径撑爆
	// 序列）。挂在无全局 HTTP 指标中间件的 agent 监听器上（主监听器
	// 已有 app_http_* 全量指标，不再重复计数）。
	ParityHTTP = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "legacy_adapter_parity_http_requests_total",
		Help: "Legacy parity HTTP calls by route template and status code",
	}, []string{"route", "code"})
)

var registerOnce sync.Once

func register() {
	registerOnce.Do(func() {
		// Registry 是 oekit metrics 的唯一抓取面；撞名说明进程内被重复
		// 注册（如测试双开），panic 暴露而不是静默吞掉。
		ekitmetrics.Registry.MustRegister(TCPFrames, TRPCRequests, ParityHTTP, LegacyAI)
	})
}

// TCPFrameResult 是 TCP 帧处置结果的受控取值集合。
const (
	TCPResultOK          = "ok"
	TCPResultUnsupported = "unsupported"
	TCPResultDecodeError = "decode_error"
)

// TRPC 传输形态的受控取值集合。
const (
	TransportJSONHTTP = "json_http"
	TransportBinary   = "binary"
)

// CountTCPFrame 统计旧 TCP 帧协议入口的一次调用。frameType 建议传
// protocol.FrameType 的 String() 形态（如 "data_small"）。
func CountTCPFrame(frameType, result string) {
	register()
	TCPFrames.WithLabelValues(strings.TrimSpace(frameType), result).Inc()
}

// CountTRPC 统计旧 tRPC 兼容层入口的一次调用（JSON HTTP 或二进制帧）。
func CountTRPC(service, method, transport string) {
	register()
	TRPCRequests.WithLabelValues(strings.TrimSpace(service), strings.TrimSpace(method), transport).Inc()
}

// CountParity 统计 parity HTTP 入口的一次调用（仅匹配到注册路由的请求）。
func CountParity(route string, statusCode int) {
	register()
	ParityHTTP.WithLabelValues(strings.TrimSpace(route), strconv.Itoa(statusCode)).Inc()
}

// LegacyAI 旧 /api/v1/ai 兼容入口（issue #4）：按路由标签与结果计数，
// 用于判断旧 AI 接口还有多少调用、何时可以下线。route 来自静态路由
// 标签集合（ai_chat / ai_sessions_list / …），result 只有
// ok / error / upstream_error 三种，序列有界。
var LegacyAI = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "legacy_adapter_ai_requests_total",
	Help: "Legacy /api/v1/ai compatibility calls by route and result",
}, []string{"route", "result"})

// CountLegacyAI 统计旧 AI 兼容入口的一次调用。
func CountLegacyAI(route, result string) {
	register()
	LegacyAI.WithLabelValues(strings.TrimSpace(route), result).Inc()
}

// ParityMiddleware 是 parity HTTP 入口的 Hertz 中间件：按路由模板
// （FullPath，不含实际 ID）与响应码计数。未匹配注册路由的请求（FullPath
// 为空，如 404 探测）不计数，避免垃圾路径制造无限序列。
func ParityMiddleware() app.HandlerFunc {
	register()
	return func(ctx context.Context, c *app.RequestContext) {
		c.Next(ctx)
		route := c.FullPath()
		if route == "" {
			return
		}
		CountParity(route, c.Response.StatusCode())
	}
}
