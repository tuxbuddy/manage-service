package rpc

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/kitex/client/callopt"
	nns "github.com/oekit/nns/client"
	ekiterr "github.com/oekit/pkg/errors"
	"github.com/oekit/tracing/traceid"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	gen "github.com/tuxbuddy/manage-service/sdk/rpc/internal/manageapi"
	"github.com/tuxbuddy/manage-service/sdk/rpc/internal/manageapi/manageservice"
)

func fakeKey() string { return "msk_" + strings.Repeat("q", 43) }

type stub struct {
	manageservice.Client
	observe func(context.Context, *gen.ObserveAgentsReq) (*gen.ObserveAgentsResp, error)
}

func (s stub) ObserveAgents(ctx context.Context, q *gen.ObserveAgentsReq, _ ...callopt.Option) (*gen.ObserveAgentsResp, error) {
	return s.observe(ctx, q)
}

func TestExplicitConfiguration(t *testing.T) {
	valid := WithAPIKey(fakeKey())
	addr := WithAddress("127.0.0.1:9090")
	n := nns.New()
	defer func() { _ = n.Close(context.Background()) }()
	for _, opts := range [][]Option{
		{}, {nil}, {valid}, {addr}, {addr, WithAPIKey("human")}, {addr, valid, valid}, {valid, WithAPIKeySource(nil)},
		{valid, addr, WithRPCTimeout(0)}, {valid, WithNNS(nil)}, {valid, WithNNS(n), addr}, {addr, WithNNS(n), valid},
		{valid, addr, addr}, {valid, WithNNS(n), WithNNS(n)},
	} {
		if c, err := NewClient(opts...); err == nil || c != nil {
			t.Fatal("ambiguous or missing configuration accepted")
		}
	}
	for _, v := range []string{"", "http://host:9090", "localhost:9090", ":9090", "127.0.0.1:65536", "127.0.0.1:0", "0.0.0.0:9090", "[::]:9000", "/tmp/sock"} {
		if _, err := NewClient(valid, WithAddress(v)); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
			t.Errorf("accepted %q", v)
		}
	}
	if _, err := NewClient(valid, addr, WithRPCTimeout(time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataDoesNotPropagateCallerCredentials(t *testing.T) {
	ctx := t.Context()
	for _, k := range []string{"Authorization", "X-API-Key", "cookie", "proxy-authorization", "x-manage-biz-status", "x-trace-id"} {
		ctx = metainfo.WithPersistentValue(ctx, k, "old")
		ctx = metainfo.WithValue(ctx, k, "old")
	}
	ctx = metainfo.WithPersistentValue(ctx, "tenant", "trace-tenant")
	out := metadata(tuxbuddy.WithRequestID(ctx, "correlation-19"), fakeKey())
	for _, k := range []string{"Authorization", "X-API-Key", "cookie", "proxy-authorization", "x-manage-biz-status", "x-api-key"} {
		if _, ok := metainfo.GetPersistentValue(out, k); ok {
			t.Errorf("leaked persistent %s", k)
		}
		if v, ok := metainfo.GetValue(out, k); ok && v == "old" {
			t.Errorf("leaked caller %s", k)
		}
	}
	if v, _ := metainfo.GetValue(out, "x-api-key"); v != fakeKey() {
		t.Fatal("wrong one-hop key")
	}
	if v, _ := metainfo.GetValue(out, "x-manage-biz-status"); v != "1" {
		t.Fatal("status opt in missing")
	}
	if v, _ := metainfo.GetPersistentValue(out, "x-trace-id"); v != "correlation-19" {
		t.Fatal("missing correlation")
	}
	if v, _ := metainfo.GetPersistentValue(out, "tenant"); v != "trace-tenant" {
		t.Fatal("lost unrelated metadata")
	}
	if v, _ := metainfo.GetPersistentValue(ctx, "Authorization"); v != "old" {
		t.Fatal("mutated caller context")
	}
	if _, ok := metainfo.GetValue(metainfo.TransferForward(metainfo.TransferForward(out)), "x-api-key"); ok {
		t.Fatal("service credential propagated twice")
	}
	unsafe := metadata(traceid.ContextWith(ctx, fakeKey()), fakeKey())
	if _, ok := metainfo.GetPersistentValue(unsafe, "x-trace-id"); ok {
		t.Fatal("sensitive trace forwarded")
	}
}

func TestInvocationClassification(t *testing.T) {
	const secret = "raw provider detail"
	key, _ := tuxbuddy.StaticAPIKey(fakeKey())
	c := &Client{keys: key, timeout: time.Second}
	for _, tc := range []struct{ err, want error }{
		{nil, tuxbuddy.ErrInvalidResponse}, {errors.New(secret), tuxbuddy.ErrUnavailable},
		{context.Canceled, context.Canceled}, {context.DeadlineExceeded, context.DeadlineExceeded},
		{ekiterr.NewBizError(1002, secret), tuxbuddy.ErrUnauthorized}, {ekiterr.NewBizError(1003, secret), tuxbuddy.ErrForbidden},
		{ekiterr.NewBizError(1004, secret), tuxbuddy.ErrNotFound}, {ekiterr.NewBizError(1008, secret), tuxbuddy.ErrRateLimited},
		{ekiterr.NewBizError(50400, secret), context.DeadlineExceeded},
	} {
		_, err := invoke(t.Context(), c, "test", func(context.Context, callopt.Option) (*int, error) { return nil, tc.err })
		if !errors.Is(err, tc.want) || strings.Contains(err.Error(), secret) {
			t.Fatalf("wrong error category %v", err)
		}
	}
	c.timeout = 10 * time.Millisecond
	_, err := invoke(t.Context(), c, "test", func(ctx context.Context, _ callopt.Option) (*int, error) { <-ctx.Done(); return new(int), nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	c.keys = func(ctx context.Context) (string, error) { return "", errors.New(secret) }
	if _, err := c.ObserveAgents(t.Context(), tuxbuddy.Query{ProjectID: 1, AgentIDs: []int64{7}}); !errors.Is(err, tuxbuddy.ErrCredential) || strings.Contains(err.Error(), secret) {
		t.Fatal("credential error not redacted")
	}
}

func TestRPCObservation(t *testing.T) {
	key, _ := tuxbuddy.StaticAPIKey(fakeKey())
	q := tuxbuddy.Query{ProjectID: 7, AgentIDs: []int64{42}}
	c := &Client{keys: key, timeout: time.Second}
	for _, items := range [][]*gen.AgentObservation{nil, {nil}, {{Id: 43, ProjectId: 7, Status: "allowed"}}, {{Id: 42, ProjectId: 8, Status: "allowed"}}, {nil, nil}} {
		c.raw = stub{observe: func(context.Context, *gen.ObserveAgentsReq) (*gen.ObserveAgentsResp, error) {
			return &gen.ObserveAgentsResp{SchemaVersion: 1, ObservedAt: 9, ProjectId: 7, Items: items}, nil
		}}
		if _, err := c.ObserveAgents(t.Context(), q); !errors.Is(err, tuxbuddy.ErrInvalidResponse) {
			t.Fatal("invalid RPC evidence accepted")
		}
	}
	c.raw = stub{observe: func(ctx context.Context, in *gen.ObserveAgentsReq) (*gen.ObserveAgentsResp, error) {
		if k, _ := metainfo.GetValue(ctx, "x-api-key"); k != fakeKey() || in.ProjectId != 7 || in.AgentIds[0] != 42 {
			t.Error("call shape mismatch")
		}
		return &gen.ObserveAgentsResp{SchemaVersion: 1, ProjectId: 7, ObservedAt: 12, Items: []*gen.AgentObservation{{Id: 42, ProjectId: 7, Status: "allowed", AgentInstalled: true, Online: true, LastSeenAt: 10}}}, nil
	}}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			s, err := c.ObserveAgents(t.Context(), q)
			if err != nil || len(s.Items) != 1 || !s.Items[0].Online {
				t.Error("concurrent read failed")
			}
		})
	}
	wg.Wait()
	if _, err := c.ObserveAgents(t.Context(), tuxbuddy.Query{}); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := agent(&gen.AgentView{Id: 1}); !errors.Is(err, tuxbuddy.ErrInvalidResponse) {
		t.Fatal("old server accepted")
	}
	if unix("") != 0 || unix("invalid") >= 0 || unix("1970-01-01T01:00:09+01:00") != 9 {
		t.Fatal("timestamp conversion")
	}
}
