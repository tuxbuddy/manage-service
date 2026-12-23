package tuxbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const maxBody = 2 << 20

// Client is a concurrency-safe, read-only HTTPS client. It has no SDK-level
// cache and never follows redirects, even on the same origin.
type Client struct {
	base         string
	http         http.Client
	keys         APIKeySource
	timeout      time.Duration
	attempts     int
	loopback     bool
	transportSet bool
	customCA     bool
}

// Option customizes NewClient.
type Option func(*Client) error

// WithAPIKey installs a fixed Manage service-account key.
func WithAPIKey(key string) Option {
	return func(c *Client) error {
		s, err := StaticAPIKey(key)
		if err != nil {
			return err
		}
		return WithAPIKeySource(s)(c)
	}
}

// WithAPIKeySource supports key rotation without recreating the connection pool.
func WithAPIKeySource(s APIKeySource) Option {
	return func(c *Client) error {
		if s == nil || c.keys != nil {
			return ErrCredential
		}
		c.keys = s
		return nil
	}
}

// WithHTTPClient shares the transport and honors a shorter client timeout.
// The caller's cookie jar and redirect policy are never used.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) error {
		if h == nil || c.transportSet {
			return ErrInvalidArgument
		}
		c.transportSet = true
		c.http.Transport = h.Transport
		c.http.Timeout = h.Timeout
		return nil
	}
}

// WithTimeout sets a total budget including all attempts. Default is 6s.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) error {
		if d <= 0 {
			return ErrInvalidArgument
		}
		c.timeout = d
		return nil
	}
}

// WithMaxAttempts enables bounded GET retries on 429, 502, 503 and 504.
// Default 1, maximum 3. A Retry-After beyond the remaining budget returns
// the original error immediately. Authentication errors are never retried.
func WithMaxAttempts(n int) Option {
	return func(c *Client) error {
		if n < 1 || n > 3 {
			return ErrInvalidArgument
		}
		c.attempts = n
		return nil
	}
}

// WithLoopbackHTTP permits cleartext only to a numeric loopback address.
// Intended for local testing and port forwarding.
func WithLoopbackHTTP() Option {
	return func(c *Client) error { c.loopback = true; return nil }
}

// NewClient accepts an HTTPS service root, optionally behind a path prefix.
// A service key is mandatory. A bearer token or browser cookie is never used.
func NewClient(baseURL string, opts ...Option) (*Client, error) {
	c := &Client{timeout: 6 * time.Second, attempts: 1}
	for _, opt := range opts {
		if opt == nil {
			return nil, ErrInvalidArgument
		}
		if err := opt(c); err != nil {
			return nil, err
		}
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, ErrInvalidArgument
	}
	allowedLocal := c.loopback && u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
	if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || u.Opaque != "" || u.RawPath != "" ||
		strings.ContainsAny(baseURL, "?#\\") || strings.Contains(u.Path, "//") ||
		(u.Path != "" && path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") && u.Path != "/") ||
		(u.Scheme != "https" && (!allowedLocal || c.customCA)) {
		return nil, fmt.Errorf("%w: expected an HTTPS service root", ErrInvalidArgument)
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, ErrInvalidArgument
		}
	}
	if c.keys == nil {
		return nil, ErrCredential
	}
	c.base = strings.TrimSuffix(u.String(), "/")
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c, nil
}

type requestIDKey struct{}

// WithRequestID propagates an optional correlation ID to either transport.
// Only 1..64 ASCII letters, digits and '-' match the server audit ID format.
func WithRequestID(ctx context.Context, id string) context.Context {
	if len(id) > 64 || strings.ContainsAny(id, "._") {
		id = ""
	}
	return context.WithValue(ctx, requestIDKey{}, safeID(id))
}

// RequestID returns the validated caller correlation ID, if set.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

func safeID(s string) string {
	if len(s) > 128 || strings.Contains(s, "msk_") {
		return ""
	}
	for _, ch := range s {
		if ch != '.' && !keyCharacter(ch) {
			return ""
		}
	}
	return s
}

func (c *Client) get(ctx context.Context, op, route string, params url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	endpoint := c.base + route
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}
	for attempt := 1; ; attempt++ {
		err := c.attempt(ctx, op, endpoint, out)
		if err == nil {
			return nil
		}
		var e *Error
		if attempt >= c.attempts || !errors.As(err, &e) {
			return err
		}
		switch e.Status {
		case 429, 502, 503, 504:
		default:
			return err
		}
		delay := e.RetryAfter
		if delay <= 0 {
			delay = time.Duration(50*attempt+rand.IntN(50)) * time.Millisecond
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (c *Client) attempt(ctx context.Context, op, endpoint string, out any) error {
	key, err := c.keys.Load(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ErrInvalidArgument
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache, no-store")
	req.Header.Set("X-API-Key", key)
	if id := RequestID(ctx); id != "" {
		req.Header.Set("X-Request-Id", id)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return &Error{Op: op, Kind: ErrUnavailable}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return &Error{Op: op, Kind: ErrUnavailable}
	}
	var envelope struct {
		Code    *int            `json:"code"`
		TraceID string          `json:"trace_id"`
		Data    json.RawMessage `json:"data"`
	}
	valid := len(raw) <= maxBody && json.Unmarshal(raw, &envelope) == nil && envelope.Code != nil
	code := 0
	if valid {
		code = *envelope.Code
	}
	trace := safeID(resp.Header.Get("X-Request-Id"))
	if trace == "" {
		trace = safeID(resp.Header.Get("X-Trace-Id"))
	}
	if trace == "" && valid {
		trace = safeID(envelope.TraceID)
	}
	if resp.StatusCode != http.StatusOK || code != 0 {
		e := ServiceError(op, resp.StatusCode, code)
		e.TraceID = trace
		e.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), time.Now())
		return e
	}
	if !valid || len(envelope.Data) == 0 || string(envelope.Data) == "null" || json.Unmarshal(envelope.Data, out) != nil {
		return &Error{Op: op, Status: resp.StatusCode, Kind: ErrInvalidResponse, TraceID: trace}
	}
	return nil
}

func retryAfter(v string, now time.Time) time.Duration {
	if n, err := strconv.ParseUint(v, 10, 32); err == nil {
		return time.Duration(n) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

// ObserveAgents uses one snapshot request and rejects unrequested rows.
func (c *Client) ObserveAgents(ctx context.Context, q Query) (Snapshot, error) {
	if err := q.Validate(); err != nil {
		return Snapshot{}, err
	}
	ids := make([]string, len(q.AgentIDs))
	for i, id := range q.AgentIDs {
		ids[i] = strconv.FormatInt(id, 10)
	}
	var w struct {
		SchemaVersion int32 `json:"schema_version"`
		ProjectID     int64 `json:"project_id"`
		ObservedAt    int64 `json:"observed_at"`
		Items         []struct {
			Observation
			Cluster    *int64 `json:"cluster_id"`
			Installed  *bool  `json:"agent_installed"`
			OnlineFlag *bool  `json:"online"`
			Heartbeat  *int64 `json:"last_seen_at"`
		} `json:"items"`
	}
	params := url.Values{"project_id": {strconv.FormatInt(q.ProjectID, 10)}, "agent_ids": {strings.Join(ids, ",")}}
	if err := c.get(ctx, "ObserveAgents", "/api/v1/agent-observations", params, &w); err != nil {
		return Snapshot{}, err
	}
	if w.Items == nil || len(w.Items) > len(ids) {
		return Snapshot{}, ErrInvalidResponse
	}
	s := Snapshot{SchemaVersion: w.SchemaVersion, ProjectID: w.ProjectID, ObservedAt: w.ObservedAt, Items: make([]Observation, len(w.Items))}
	for i, r := range w.Items {
		if r.Cluster == nil || r.Installed == nil || r.OnlineFlag == nil || r.Heartbeat == nil {
			return Snapshot{}, ErrInvalidResponse
		}
		a := r.Observation
		a.ClusterID, a.AgentInstalled, a.Online, a.LastSeenAt = *r.Cluster, *r.Installed, *r.OnlineFlag, *r.Heartbeat
		s.Items[i] = a
	}
	if err := s.Validate(q); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}
