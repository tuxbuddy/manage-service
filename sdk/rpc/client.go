// Package rpc is the Kitex transport for the TuxBuddy service SDK.
// It uses the caller's NNS service client or an explicit address, never an
// implicit fallback. The generated wire types are private to this package.
package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/client/callopt"
	"github.com/cloudwego/kitex/pkg/loadbalance"
	"github.com/cloudwego/kitex/pkg/loadbalance/lbcache"
	ekit "github.com/oekit/kitex"
	nnskitex "github.com/oekit/kitex/nns/kitex"
	kitexotel "github.com/oekit/kitex/observability/tracing/instrumentation/kitexotel"
	nnsclient "github.com/oekit/nns/client"
	ekiterr "github.com/oekit/pkg/errors"
	"github.com/oekit/tracing/traceid"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	gen "github.com/tuxbuddy/manage-service/sdk/rpc/internal/manageapi"
	"github.com/tuxbuddy/manage-service/sdk/rpc/internal/manageapi/manageservice"
)

// DiscoveryName is the RPC registration, independent from the HTTP listener.
const DiscoveryName = "manage-service-rpc"

type options struct {
	limit   int
	nns     *nnsclient.ServiceClient
	address string
	timeout time.Duration
	keys    tuxbuddy.APIKeySource
}

// Option configures a new Kitex client.
type Option func(*options) error

// WithNNS resolves manage-service-rpc via the calling process's NNS client.
// The caller owns the NNS client's lifecycle.
func WithNNS(n *nnsclient.ServiceClient) Option {
	return func(o *options) error {
		if n == nil || o.nns != nil || o.address != "" {
			return tuxbuddy.ErrInvalidArgument
		}
		o.nns = n
		return nil
	}
}

// WithAddress selects a fixed IP:port for a trusted network or local tunnel.
// It cannot be combined with WithNNS. No address is inferred.
func WithAddress(addr string) Option {
	return func(o *options) error {
		host, p, err := net.SplitHostPort(addr)
		port, perr := strconv.ParseUint(p, 10, 16)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || ip.IsUnspecified() || perr != nil || port == 0 || o.nns != nil || o.address != "" {
			return tuxbuddy.ErrInvalidArgument
		}
		o.address = addr
		return nil
	}
}

// WithMaxInFlight bounds active RPCs, including key resolution, across a
// standalone client or all views of a pool. Waiting uses the same timeout.
// Pools default to 16, standalone clients retain the original unbounded setting.
func WithMaxInFlight(n int) Option {
	return func(o *options) error {
		if n < 1 || n > 1024 || o.limit != 0 {
			return tuxbuddy.ErrInvalidArgument
		}
		o.limit = n
		return nil
	}
}

// WithRPCTimeout limits a call, including key lookup. Default 6 seconds.
func WithRPCTimeout(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return tuxbuddy.ErrInvalidArgument
		}
		o.timeout = d
		return nil
	}
}

// WithAPIKey uses a fixed service-account credential.
func WithAPIKey(key string) Option {
	return func(o *options) error {
		s, err := tuxbuddy.StaticAPIKey(key)
		if err != nil {
			return err
		}
		return WithAPIKeySource(s)(o)
	}
}

// WithAPIKeySource supports mounted file rotation and secret managers.
func WithAPIKeySource(s tuxbuddy.APIKeySource) Option {
	return func(o *options) error {
		if s == nil || o.keys != nil {
			return tuxbuddy.ErrCredential
		}
		o.keys = s
		return nil
	}
}

// Client is a concurrency-safe read client. Reuse it per upstream.
type Client struct {
	life      *lifecycle
	projectID int64
	raw       manageservice.Client
	keys      tuxbuddy.APIKeySource
	timeout   time.Duration
}

var _ tuxbuddy.Observer = (*Client)(nil)

// NewClient requires explicit service discovery and credentials. TTHeader is
// plaintext: use a trusted service mesh or a secure tunnel for network privacy.
func NewClient(opts ...Option) (*Client, error) { return newClient(false, opts...) }

func newClient(pool bool, opts ...Option) (*Client, error) {
	o := options{timeout: 6 * time.Second}
	for _, f := range opts {
		if f == nil {
			return nil, tuxbuddy.ErrInvalidArgument
		}
		if err := f(&o); err != nil {
			return nil, err
		}
	}
	if (!pool && o.keys == nil) || (pool && o.keys != nil) {
		return nil, tuxbuddy.ErrCredential
	}
	var dial client.Option
	switch {
	case o.nns != nil:
		dial = client.WithResolver(nnskitex.NewResolver(o.nns))
	case o.address != "":
		dial = client.WithHostPorts(o.address)
	default:
		return nil, fmt.Errorf("%w: provide WithNNS or WithAddress", tuxbuddy.ErrInvalidArgument)
	}
	// A shared Kitex factory is keyed by resolver name. Independent NNS
	// clients can point at different environments with the same service name.
	config := []client.Option{dial, client.WithRPCTimeout(o.timeout),
		client.WithConnectTimeout(min(time.Second, o.timeout)),
		client.WithLoadBalancer(loadbalance.NewWeightedRoundRobinBalancer(), &lbcache.Options{Cacheable: false})}
	config = append(config, client.WithSuite(kitexotel.NewClientTracingSuite()))
	config = append(config, ekit.WithBizErrorBridge())
	raw, closer, err := manageservice.NewManagedClient(DiscoveryName, config...)
	if err != nil {
		return nil, tuxbuddy.ErrUnavailable
	}
	life := &lifecycle{closer: closer}
	if pool && o.limit == 0 {
		o.limit = tuxbuddy.MaxConcurrency
	}
	if o.limit > 0 {
		life.slots = make(chan struct{}, o.limit)
	}
	return &Client{raw: raw, keys: o.keys, timeout: o.timeout, life: life}, nil
}

// metadata strips inherited identities, then adds the Manage credential as
// one-hop data. The caller's context is unchanged and trace propagation stays on.
func metadata(ctx context.Context, key string) context.Context {
	strip := func(k, _ string) bool {
		switch strings.ToLower(k) {
		case "authorization", "proxy-authorization", "cookie", "x-api-key", "x-manage-biz-status", "x-trace-id":
			ctx = metainfo.DelPersistentValue(ctx, k)
			ctx = metainfo.DelValue(ctx, k)
		}
		return true
	}
	metainfo.RangePersistentValues(ctx, strip)
	metainfo.RangeValues(ctx, strip)
	ctx = metainfo.WithValue(ctx, "x-api-key", key)
	ctx = metainfo.WithValue(ctx, "x-manage-biz-status", "1")
	id := tuxbuddy.RequestID(ctx)
	if id == "" {
		id = traceid.FromContext(ctx)
		if id == "" {
			id, _ = traceid.SpanTraceFromContext(ctx)
		}
		id = tuxbuddy.RequestID(tuxbuddy.WithRequestID(ctx, id))
	}
	if id != "" {
		ctx = metainfo.WithPersistentValue(ctx, "x-trace-id", id)
	}
	return ctx
}

func invoke[T any](ctx context.Context, c *Client, op string, fn func(context.Context, callopt.Option) (*T, error)) (*T, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if c.life != nil {
		if c.life.slots != nil {
			select {
			case c.life.slots <- struct{}{}:
				defer func() { <-c.life.slots }()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if c.life.isClosed() {
			return nil, tuxbuddy.ErrUnavailable
		}
	}
	key, err := c.keys.Load(ctx)
	if err != nil {
		return nil, err
	}
	if c.life != nil {
		c.life.mu.RLock()
		defer c.life.mu.RUnlock()
		if c.life.closed {
			return nil, tuxbuddy.ErrUnavailable
		}
	}
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	out, err := fn(metadata(ctx, key), callopt.WithRPCTimeout(remaining))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var be *ekiterr.BizError
		if errors.As(err, &be) && be != nil {
			if be.BizCode == 50400 {
				return nil, context.DeadlineExceeded
			}
			return nil, tuxbuddy.ServiceError(op, 0, be.BizCode)
		}
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, &tuxbuddy.Error{Op: op, Kind: tuxbuddy.ErrUnavailable}
	}
	if out == nil {
		return nil, tuxbuddy.ErrInvalidResponse
	}
	return out, nil
}

// ObserveAgents makes one RPC. No switch to HTTP, unscoped list operation,
// or stale response is attempted on failure.
func (c *Client) ObserveAgents(ctx context.Context, q tuxbuddy.Query) (tuxbuddy.Snapshot, error) {
	if err := q.Validate(); err != nil {
		return tuxbuddy.Snapshot{}, err
	}
	if c.projectID != 0 && c.projectID != q.ProjectID {
		return tuxbuddy.Snapshot{}, tuxbuddy.ErrForbidden
	}
	resp, err := invoke(ctx, c, "ObserveAgents", func(ctx context.Context, opt callopt.Option) (*gen.ObserveAgentsResp, error) {
		return c.raw.ObserveAgents(ctx, &gen.ObserveAgentsReq{ProjectId: q.ProjectID, AgentIds: q.AgentIDs}, opt)
	})
	if err != nil {
		return tuxbuddy.Snapshot{}, err
	}
	if resp.Items == nil || len(resp.Items) > len(q.AgentIDs) {
		return tuxbuddy.Snapshot{}, tuxbuddy.ErrInvalidResponse
	}
	s := tuxbuddy.Snapshot{SchemaVersion: resp.SchemaVersion, ProjectID: resp.ProjectId, ObservedAt: resp.ObservedAt, Items: make([]tuxbuddy.Observation, len(resp.Items))}
	for i, a := range resp.Items {
		if a == nil {
			return tuxbuddy.Snapshot{}, tuxbuddy.ErrInvalidResponse
		}
		s.Items[i] = tuxbuddy.Observation{ID: a.Id, ProjectID: a.ProjectId, ClusterID: a.ClusterId, AgentUUID: a.AgentUuid,
			Arch: a.Arch, AgentVersion: a.AgentVersion, Status: a.Status, AgentInstalled: a.AgentInstalled, Online: a.Online, LastSeenAt: a.LastSeenAt}
	}
	if err := s.Validate(q); err != nil {
		return tuxbuddy.Snapshot{}, err
	}
	return s, nil
}
