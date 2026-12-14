package rpcx

import (
	"context"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/oekit/tracing/traceid"
)

// TestClientTraceWritesPersistentMeta 客户端中间件把 ctx 里的 trace_id
// 写进 TTHeader 持久 metainfo（跨 Kitex 边界的载体）。
func TestClientTraceWritesPersistentMeta(t *testing.T) {
	mw := ClientTraceMiddleware()
	var got string
	var ok bool
	next := func(ctx context.Context, _, _ any) error {
		got, ok = metainfo.GetPersistentValue(ctx, TraceIDMetaKey)
		return nil
	}

	ctx := traceid.ContextWith(context.Background(), "trace-abc-123")
	if err := mw(next)(ctx, nil, nil); err != nil {
		t.Fatalf("middleware: %v", err)
	}
	if !ok || got != "trace-abc-123" {
		t.Fatalf("persistent metainfo = (%q, %v), want (trace-abc-123, true)", got, ok)
	}
}

// TestClientTraceDoesNotFabricate ctx 无 trace_id 时原样放行、不伪造
// （不写任何 metainfo）。
func TestClientTraceDoesNotFabricate(t *testing.T) {
	mw := ClientTraceMiddleware()
	var sawKey bool
	next := func(ctx context.Context, _, _ any) error {
		_, sawKey = metainfo.GetPersistentValue(ctx, TraceIDMetaKey)
		return nil
	}
	if err := mw(next)(context.Background(), nil, nil); err != nil {
		t.Fatalf("middleware: %v", err)
	}
	if sawKey {
		t.Fatal("must not fabricate trace_id when ctx has none")
	}
}

// TestServerTraceRestoresFromMeta 服务端中间件从持久 metainfo 恢复
// trace_id 进 ctx（handler 侧读取口径 traceid.FromContext）。
func TestServerTraceRestoresFromMeta(t *testing.T) {
	mw := ServerTraceMiddleware()
	var got string
	next := func(ctx context.Context, _, _ any) error {
		got = traceid.FromContext(ctx)
		return nil
	}

	ctx := metainfo.WithPersistentValue(context.Background(), TraceIDMetaKey, "trace-xyz-789")
	if err := mw(next)(ctx, nil, nil); err != nil {
		t.Fatalf("middleware: %v", err)
	}
	if got != "trace-xyz-789" {
		t.Fatalf("restored trace_id = %q, want trace-xyz-789", got)
	}
}

// TestServerTraceNoFabrication 无持久 metainfo 且无 OTel span 时
// 不伪造 trace_id（与 client 侧同一口径）。
func TestServerTraceNoFabrication(t *testing.T) {
	mw := ServerTraceMiddleware()
	var got string
	next := func(ctx context.Context, _, _ any) error {
		got = traceid.FromContext(ctx)
		return nil
	}
	if err := mw(next)(context.Background(), nil, nil); err != nil {
		t.Fatalf("middleware: %v", err)
	}
	if got != "" {
		t.Fatalf("trace_id = %q, must be empty when nothing to restore", got)
	}
}
