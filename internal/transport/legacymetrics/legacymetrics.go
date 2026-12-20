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
		ekitmetrics.Registry.MustRegister(ParityHTTP, LegacyAI)
	})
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
