package rpcx

import (
	"context"
	"testing"
	"time"

	"github.com/bytedance/gopkg/cloud/metainfo"
)

// TestWithAPIKeyOption 选项装配：密钥进 Options；缺省为空（不注入）。
func TestWithAPIKeyOption(t *testing.T) {
	o, err := NewOptions("dep:9090", time.Second, WithAPIKey("msk_abc"))
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	if o.APIKey != "msk_abc" {
		t.Fatalf("APIKey = %q, want msk_abc", o.APIKey)
	}
	o2, err := NewOptions("dep:9090", time.Second)
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	if o2.APIKey != "" {
		t.Fatalf("APIKey default = %q, want empty", o2.APIKey)
	}
}

// TestAPIKeyMiddlewareWritesPersistentMeta 出站中间件把密钥写进
// x-api-key TTHeader 持久 metainfo（服务端校验中间件的读取口径）。
func TestAPIKeyMiddlewareWritesPersistentMeta(t *testing.T) {
	mw := apiKeyMiddleware("msk_wire")
	var got string
	var ok bool
	next := func(ctx context.Context, _, _ any) error {
		got, ok = metainfo.GetPersistentValue(ctx, APIKeyMetaKey)
		return nil
	}
	if err := mw(next)(context.Background(), nil, nil); err != nil {
		t.Fatalf("middleware: %v", err)
	}
	if !ok || got != "msk_wire" {
		t.Fatalf("persistent metainfo = (%q, %v), want (msk_wire, true)", got, ok)
	}
}

// TestAPIKeyMiddlewareEmptyKeyNoop 未配密钥时不写空 metadata
// （空值等同未携带，但不制造无意义的头）。
func TestAPIKeyMiddlewareEmptyKeyNoop(t *testing.T) {
	mw := apiKeyMiddleware("")
	var saw bool
	next := func(ctx context.Context, _, _ any) error {
		_, saw = metainfo.GetPersistentValue(ctx, APIKeyMetaKey)
		return nil
	}
	if err := mw(next)(context.Background(), nil, nil); err != nil {
		t.Fatalf("middleware: %v", err)
	}
	if saw {
		t.Fatal("must not write empty x-api-key metadata")
	}
}
