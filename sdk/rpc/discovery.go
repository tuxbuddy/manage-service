package rpc

import (
	"context"
	"net"
	"net/netip"
	"regexp"
	"strings"

	"github.com/oekit/registry"
	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

// KubernetesDNS is a restricted NNS discoverer for one ClusterIP service.
// Its zero value targets manage-service-rpc.manage.svc.cluster.local.:9090.
// Use trusted process configuration only. Headless, public, multi-address
// and non-IPv4 responses are rejected. NNS owns caching and refresh.
type KubernetesDNS struct {
	Namespace     string
	ClusterDomain string
	Port          int
	LookupNetIP   func(context.Context, string, string) ([]netip.Addr, error)
}

var _ registry.Discoverer = KubernetesDNS{}
var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Discover returns a single private IPv4 address for the dedicated RPC service.
func (d KubernetesDNS) Discover(ctx context.Context, service string) ([]registry.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.Namespace == "" {
		d.Namespace = "manage"
	}
	if d.ClusterDomain == "" {
		d.ClusterDomain = "cluster.local"
	}
	if d.Port == 0 {
		d.Port = 9090
	}
	if d.LookupNetIP == nil {
		d.LookupNetIP = net.DefaultResolver.LookupNetIP
	}
	if service != DiscoveryName || d.Port < 1 || d.Port > 65535 || !dnsLabel.MatchString(d.Namespace) || len(d.ClusterDomain) > 253 {
		return nil, tuxbuddy.ErrInvalidArgument
	}
	for _, label := range strings.Split(d.ClusterDomain, ".") {
		if !dnsLabel.MatchString(label) {
			return nil, tuxbuddy.ErrInvalidArgument
		}
	}
	host := DiscoveryName + "." + d.Namespace + ".svc." + d.ClusterDomain + "."
	if len(host) > 254 {
		return nil, tuxbuddy.ErrInvalidArgument
	}
	addrs, err := d.LookupNetIP(ctx, "ip4", host)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(addrs) != 1 || !addrs[0].Is4() || !addrs[0].IsPrivate() {
		return nil, tuxbuddy.ErrUnavailable
	}
	return []registry.Instance{{Service: service, IP: addrs[0].String(), Port: d.Port, Weight: 1}}, nil
}

// DiscoverAll is identical because a ClusterIP denotes one virtual endpoint.
func (d KubernetesDNS) DiscoverAll(ctx context.Context, service string) ([]registry.Instance, error) {
	return d.Discover(ctx, service)
}
