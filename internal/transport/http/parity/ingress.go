// manage-service 内置中继入口（manage-service#83）HTTP 面：
// 配置读取/保存（热生效）与经入口节点的管理 API 反向代理。
package parity

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/oekit/concurrency/async"

	relayapp "github.com/tuxbuddy/manage-service/internal/app/relay"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/relayingress"
)

func getRelayIngress(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.GetIngressConfig(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ingress": view, "ingress_enabled": S().Relay.IngressEnabled()})
}

func updateRelayIngress(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req relayapp.IngressInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Relay.UpdateIngressConfig(ctx, user, projectID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ingress": view, "ingress_enabled": true})
}

func ingressProxyError(err error) error {
	switch relayingress.CodeOf(err) {
	case relayingress.ErrCodeDenied:
		return apperrors.New(apperrors.CodeForbidden, err.Error())
	case relayingress.ErrCodeBadRequest:
		return apperrors.BadRequest(err.Error())
	default:
		return apperrors.New(apperrors.CodeServiceUnavailable, err.Error())
	}
}

// proxyRelayIngress 透传管理 API 请求到目标节点的 service：
//
//	ANY /api/v1/projects/:project_id/relay/ingress/proxy/*path?target=/x&service=http
//
// wildcard path 为远端服务路径；其余 query 参数原样转发（target/service 除外）。
// 请求经项目内置 relay 入口节点 OPEN 到 target 节点，ACL 在入口 Dial 前裁决，
// OPEN 审计直接落 relay_open_events。
func proxyRelayIngress(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Relay.CheckProjectAccess(ctx, user, projectID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	target := strings.TrimSpace(string(c.Query("target")))
	service := strings.TrimSpace(string(c.Query("service")))
	if target == "" || service == "" {
		resp.Fail(ctx, c, apperrors.BadRequest("target and service are required"))
		return
	}
	conn, err := S().Relay.DialIngress(ctx, projectID, target, service)
	if err != nil {
		resp.Fail(ctx, c, ingressProxyError(err))
		return
	}
	rawPath := string(c.Param("path"))
	if rawPath == "" {
		rawPath = "/"
	}
	if !strings.HasPrefix(rawPath, "/") {
		rawPath = "/" + rawPath
	}
	q, _ := url.ParseQuery(string(c.Request.URI().QueryString()))
	q.Del("target")
	q.Del("service")
	upstreamURL := "http://relay-ingress" + rawPath
	if encoded := q.Encode(); encoded != "" {
		upstreamURL += "?" + encoded
	}
	var body io.Reader
	switch string(c.Method()) {
	case http.MethodGet, http.MethodHead:
	default:
		if raw := c.Request.Body(); len(raw) > 0 {
			body = bytes.NewReader(raw)
		}
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	req, reqErr := http.NewRequestWithContext(reqCtx, string(c.Method()), upstreamURL, body)
	if reqErr != nil {
		cancel()
		_ = conn.Close()
		resp.Fail(ctx, c, apperrors.BadRequest("invalid relay ingress request"))
		return
	}
	c.Request.Header.VisitAll(func(key, value []byte) {
		name := string(key)
		lower := strings.ToLower(name)
		switch lower {
		case "host", "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
			"te", "trailer", "transfer-encoding", "upgrade", "content-length",
			"cookie", "authorization":
			return
		}
		req.Header.Add(name, string(value))
	})
	var dialMu sync.Mutex
	used := false
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialMu.Lock()
			defer dialMu.Unlock()
			if used {
				return nil, errors.New("relay ingress proxy connection already used")
			}
			used = true
			return conn, nil
		},
	}
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	upstream, err := client.Do(req)
	if err != nil {
		cancel()
		_ = conn.Close()
		resp.Fail(ctx, c, apperrors.New(apperrors.CodeServiceUnavailable, "relay ingress proxy failed: "+err.Error()))
		return
	}
	for name, values := range upstream.Header {
		lower := strings.ToLower(name)
		switch lower {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
			"te", "trailer", "transfer-encoding", "upgrade", "content-length":
			continue
		}
		for i, value := range values {
			if i == 0 {
				c.Response.Header.Set(name, value)
			} else {
				c.Response.Header.Add(name, value)
			}
		}
	}
	c.Response.SetStatusCode(upstream.StatusCode)
	reader, writer := io.Pipe()
	c.SetBodyStream(reader, -1)
	async.GoSafeLabeled("relay-ingress-proxy", func() {
		defer cancel()
		defer upstream.Body.Close()
		defer conn.Close()
		defer writer.Close()
		_, _ = io.Copy(writer, upstream.Body)
	})
}
