package rpc

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/kitex/client/callopt"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	gen "github.com/tuxbuddy/manage-service/sdk/rpc/internal/manageapi"
)

func TestRestrictedClusterDiscovery(t *testing.T) {
	ctx := t.Context()
	d := KubernetesDNS{LookupNetIP: func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip4" || host != "manage-service-rpc.manage.svc.cluster.local." {
			t.Fatal("unexpected lookup")
		}
		return []netip.Addr{netip.MustParseAddr("10.20.0.5")}, nil
	}}
	rows, err := d.DiscoverAll(ctx, DiscoveryName)
	if err != nil || len(rows) != 1 || rows[0].IP != "10.20.0.5" || rows[0].Port != 9090 || rows[0].Service != DiscoveryName {
		t.Fatal(rows, err)
	}
	if _, err = d.Discover(ctx, "other"); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
		t.Fatal(err)
	}
	for _, v := range []KubernetesDNS{{Namespace: "untrusted.domain"}, {ClusterDomain: "host:90"}, {Port: 65536}, {ClusterDomain: "."}} {
		if _, err := v.Discover(ctx, DiscoveryName); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	ip := netip.MustParseAddr("10.0.0.1")
	for _, ips := range [][]netip.Addr{nil, {ip, ip}, {netip.MustParseAddr("127.0.0.1")}, {netip.MustParseAddr("192.0.2.5")}, {netip.MustParseAddr("fd00::1")}} {
		d.LookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) { return ips, nil }
		if _, err := d.Discover(ctx, DiscoveryName); !errors.Is(err, tuxbuddy.ErrUnavailable) {
			t.Fatal("ambiguous endpoint", ips, err)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.Discover(ctx, DiscoveryName); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSharedTransportCredentialIsolation(t *testing.T) {
	addr := WithAddress("127.0.0.1:9090")
	keys := func(_ context.Context, id int64) (tuxbuddy.APIKeySource, error) {
		switch id {
		case 7:
			return tuxbuddy.StaticAPIKey(fakeKey())
		case 8:
			return tuxbuddy.StaticAPIKey("msk_" + strings.Repeat("b", 43))
		case 9:
			return nil, tuxbuddy.ErrForbidden
		}
		return nil, errors.New("sensitive detail")
	}
	for _, opts := range [][]Option{{addr, WithAPIKey(fakeKey())}, {addr, WithMaxInFlight(-1)}, {addr, WithMaxInFlight(2), WithMaxInFlight(1)}} {
		if _, err := NewProjectPool(keys, opts...); err == nil {
			t.Fatal("invalid configuration")
		}
	}
	p, err := NewProjectPool(keys, addr, WithMaxInFlight(2))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	if _, err = p.Observer(t.Context(), 9); !errors.Is(err, tuxbuddy.ErrForbidden) {
		t.Fatal(err)
	}
	if _, err = p.Observer(t.Context(), 77); !errors.Is(err, tuxbuddy.ErrCredential) || strings.Contains(err.Error(), "sensitive") {
		t.Fatal(err)
	}
	var calls, active atomic.Int32
	p.transport.raw = stub{observe: func(ctx context.Context, q *gen.ObserveAgentsReq) (*gen.ObserveAgentsResp, error) {
		if active.Add(1) > 2 {
			t.Error("concurrency budget exceeded")
		}
		defer active.Add(-1)
		calls.Add(1)
		source, _ := keys(ctx, q.ProjectId)
		want, _ := source.Load(ctx)
		if got, _ := metainfo.GetValue(ctx, "x-api-key"); got != want {
			t.Error("credential crossover")
		}
		return &gen.ObserveAgentsResp{ProjectId: q.ProjectId, SchemaVersion: 1, ObservedAt: 9, Items: []*gen.AgentObservation{}}, nil
	}}
	c, err := p.Client(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	q := tuxbuddy.Query{ProjectID: 8, AgentIDs: []int64{1}}
	check := func(err error) {
		if !errors.Is(err, tuxbuddy.ErrForbidden) {
			t.Fatal("client escaped bound project", err)
		}
	}
	_, err = c.ObserveAgents(t.Context(), q)
	check(err)
	_, err = c.GetAgent(t.Context(), 8, 1)
	check(err)
	_, err = c.ListAgents(t.Context(), tuxbuddy.AgentQuery{ProjectID: 8})
	check(err)
	_, err = c.GetRepository(t.Context(), 8, 1)
	check(err)
	_, err = c.ListRepositoryTasks(t.Context(), tuxbuddy.TaskQuery{ProjectID: 8, RepositoryID: 1})
	check(err)
	_, err = c.GetCommandAction(t.Context(), 8, 1)
	check(err)
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			id := int64(7 + i%2)
			o, err := p.Observer(t.Context(), id)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = o.ObserveAgents(t.Context(), tuxbuddy.Query{ProjectID: id, AgentIDs: q.AgentIDs}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 100 {
		t.Fatal(calls.Load())
	}
	for range 5 {
		wg.Go(func() {
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, err = p.Client(t.Context(), 7); !errors.Is(err, tuxbuddy.ErrUnavailable) {
		t.Fatal(err)
	}
	q.ProjectID = 7
	if _, err = c.ObserveAgents(t.Context(), q); !errors.Is(err, tuxbuddy.ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestLimitAndClose(t *testing.T) {
	c, err := NewClient(WithAPIKey(fakeKey()), WithAddress("127.0.0.1:9090"), WithMaxInFlight(1))
	if err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = invoke(t.Context(), c, "first", func(context.Context, callopt.Option) (*int, error) {
			close(entered)
			<-release
			return new(int), nil
		})
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, err = invoke(ctx, c, "waiting", func(context.Context, callopt.Option) (*int, error) { t.Error("bypassed budget"); return new(int), nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		close(release)
		t.Fatalf("closed in-flight transport: %v", err)
	case <-time.After(5 * time.Millisecond):
	}
	close(release)
	<-done
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}
