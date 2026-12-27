package rpc

import (
	"context"
	"io"
	"sync"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

// lifecycle serializes Kitex Close against in-flight operations.
type lifecycle struct {
	slots  chan struct{}
	mu     sync.RWMutex
	closer io.Closer
	closed bool
	err    error
}

func (l *lifecycle) isClosed() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.closed
}

func (l *lifecycle) close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		if l.closer.Close() != nil {
			l.err = tuxbuddy.ErrUnavailable
		}
	}
	return l.err
}

// Close waits for in-flight RPCs and releases this standalone client's
// transport once. For views borrowed from ProjectPool, close the pool instead.
// A caller-supplied NNS instance always remains caller-owned.
func (c *Client) Close() error {
	if c == nil || c.projectID != 0 {
		return nil
	}
	return c.life.close()
}

// ProjectPool shares one discovery/connection pool across credentials. Each
// Client call returns a small project-bound view. No map grows with project
// cardinality, no key is cached, and each RPC reloads its own credential.
type ProjectPool struct {
	transport *Client
	keys      tuxbuddy.ProjectKeys
}

// NewProjectPool accepts WithNNS or WithAddress and an optional timeout.
// Passing a global credential as well as a key provider is invalid.
func NewProjectPool(keys tuxbuddy.ProjectKeys, opts ...Option) (*ProjectPool, error) {
	if keys == nil {
		return nil, tuxbuddy.ErrCredential
	}
	c, err := newClient(true, opts...)
	if err != nil {
		return nil, err
	}
	return &ProjectPool{transport: c, keys: keys}, nil
}

// Client resolves the requested project without falling back to other keys.
// The returned view is valid until the pool closes.
func (p *ProjectPool) Client(ctx context.Context, projectID int64) (*Client, error) {
	if p == nil || p.transport == nil || projectID <= 0 {
		return nil, tuxbuddy.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := p.transport
	if c.life.isClosed() {
		return nil, tuxbuddy.ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	source, err := p.keys(ctx, projectID)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || source == nil {
		if err == tuxbuddy.ErrForbidden {
			return nil, tuxbuddy.ErrForbidden
		}
		return nil, tuxbuddy.ErrCredential
	}
	return &Client{raw: c.raw, life: c.life, timeout: c.timeout, projectID: projectID, keys: source}, nil
}

// Observer is directly usable as a tuxbuddy.ObserverForProject.
func (p *ProjectPool) Observer(ctx context.Context, projectID int64) (tuxbuddy.Observer, error) {
	c, err := p.Client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Close waits for current calls and invalidates all borrowed views.
func (p *ProjectPool) Close() error {
	if p == nil {
		return nil
	}
	return p.transport.Close()
}
