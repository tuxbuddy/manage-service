package rpcx

import (
	"context"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/oekit/tracing/traceid"
	"go.opentelemetry.io/otel/trace"
)

// Kitex 边界 trace_id 透传（TTHeader 持久 metainfo）：
//
// oekit hmw 产出的 trace_id 只在 HTTP 进程内有效，kitexotel suite 只传
// traceparent/tracestate/baggage（OTel），不传 X-Trace-Id —— 主链路 trace_id
// 会断在第一跳 RPC。本文件用 TTHeader 持久 metainfo 把 trace_id 带过 Kitex
// 边界，并在两端做 OTel span 双源兜底：
//
//   - client 侧：ctx 有 oekit trace_id → 持久头下发；无则回退 OTel span 的
//     trace ID；
//   - server 侧：持久头恢复 ctx；无则回退 server span 的 trace ID。
//
// TTHeader 传输已由 kitexotel suite 启用（持久 metainfo 上线的必要条件）。

// TraceIDMetaKey TTHeader 持久 metainfo 键（对齐 hmw 的 X-Trace-Id 语义）。
const TraceIDMetaKey = "x-trace-id"

// resolveTraceID trace_id 双源解析：oekit ctx value 优先，OTel span 兜底。
func resolveTraceID(ctx context.Context) string {
	if id := traceid.FromContext(ctx); id != "" {
		return id
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		return sc.TraceID().String()
	}
	return ""
}

// ClientTraceMiddleware 出站中间件：把 trace_id 打进 TTHeader 持久 metainfo。
// 无 trace_id（两源皆空）时原样放行——不伪造。
func ClientTraceMiddleware() endpoint.Middleware {
	return func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp interface{}) error {
			if id := resolveTraceID(ctx); id != "" {
				ctx = metainfo.WithPersistentValue(ctx, TraceIDMetaKey, id)
			}
			return next(ctx, req, resp)
		}
	}
}

// ServerTraceMiddleware 入站中间件：从 TTHeader 持久 metainfo 恢复 trace_id 进 ctx。
func ServerTraceMiddleware() endpoint.Middleware {
	return func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp interface{}) error {
			id := TraceIDHeaderFromMeta(ctx)
			if id == "" {
				if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
					id = sc.TraceID().String()
				}
			}
			if id != "" {
				ctx = traceid.ContextWith(ctx, id)
				ctx = metainfo.WithValue(ctx, TraceIDMetaKey, id)
			}
			return next(ctx, req, resp)
		}
	}
}

// TraceIDHeaderFromMeta 读 TTHeader 持久 metainfo 里的 trace_id（空 = 未传）。
func TraceIDHeaderFromMeta(ctx context.Context) string {
	v, _ := metainfo.GetPersistentValue(ctx, TraceIDMetaKey)
	return v
}
