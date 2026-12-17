package parity

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/hashicorp/yamux"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func writeFrameTest(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(raw)))
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	_, err = w.Write(raw)
	return err
}

func readFrameTest(r io.Reader, out any) error {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(head[:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return err
	}
	return json.Unmarshal(buf, out)
}

type testHello struct {
	V      int    `json:"v"`
	NodeID string `json:"node_id"`
}
type testHelloAck struct {
	V      int    `json:"v"`
	OK     bool   `json:"ok"`
	NodeID string `json:"node_id,omitempty"`
}
type testOpenRequest struct {
	V       int    `json:"v"`
	Target  string `json:"target"`
	Service string `json:"service"`
	TraceID string `json:"trace_id,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Hops    int    `json:"hops,omitempty"`
}
type testOpenResponse struct {
	V       int    `json:"v"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
}

// startFakeRelayChild 启动一个兼容 relay 线协议的假子节点：接受 Hello、
// 响应 OPEN 并返回固定 HTTP 响应（模拟隔离区 D 节点）。
func startFakeRelayChild(t *testing.T, nodeID string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fake child listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				var hello testHello
				if err := readFrameTest(c, &hello); err != nil {
					_ = c.Close()
					return
				}
				if err := writeFrameTest(c, testHelloAck{V: 1, OK: true, NodeID: nodeID}); err != nil {
					_ = c.Close()
					return
				}
				cfg := yamux.DefaultConfig()
				cfg.LogOutput = io.Discard
				sess, err := yamux.Server(c, cfg)
				if err != nil {
					_ = c.Close()
					return
				}
				defer sess.Close()
				for {
					stream, err := sess.AcceptStream()
					if err != nil {
						return
					}
					go func(st *yamux.Stream) {
						defer st.Close()
						var req testOpenRequest
						if err := readFrameTest(st, &req); err != nil {
							return
						}
						if err := writeFrameTest(st, testOpenResponse{V: 1, OK: true}); err != nil {
							return
						}
						_, _ = st.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\nConnection: close\r\n\r\nhello-from-d"))
					}(stream)
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}

// relayProxyCall 直接通过 Hertz engine 执行代理请求。
func relayProxyCall(t *testing.T, env *relayEnv, path string) (int, string) {
	t.Helper()
	rec := ut.PerformRequest(env.h.Engine, http.MethodGet, path, nil,
		ut.Header{Key: "Content-Type", Value: "application/json"})
	return rec.Code, string(rec.Body.Bytes())
}

func TestRelayIngressConfigProxyACLAuditHotReload(t *testing.T) {
	env := newRelayEnvWithConfig(t, func(cfg *conf.Config) {
		cfg.Relay.ACLEnabled = true
		cfg.Relay.AuditEnabled = true
		cfg.Relay.IngressEnabled = true
	})
	fakeAddr := startFakeRelayChild(t, "/svc/a/b/c/d")
	ingressBase := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/ingress"
	proxyBase := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/ingress/proxy/health"

	// 配置合法性校验。
	_, code, _, _ := relayPerform(t, env.h, http.MethodPut, ingressBase,
		aclJSON(t, map[string]any{"enabled": true, "node_id": "bad"}))
	if code == 0 {
		t.Fatal("invalid ingress node_id accepted")
	}

	// 保存启用配置（热启动入口节点，dial=self 连向 fake 子节点）。
	cfgBody := map[string]any{
		"enabled": true, "node_id": "/svc/a", "listen": "",
		"links": []map[string]any{{"peer_id": "/svc/a/b/c/d", "addr": fakeAddr, "dial": "self"}},
		"tls":   map[string]any{},
	}
	_, code, msg, _ := relayPerform(t, env.h, http.MethodPut, ingressBase, aclJSON(t, cfgBody))
	if code != 0 {
		t.Fatalf("put ingress config code=%d msg=%s", code, msg)
	}

	// ACL 开启且无规则：默认拒绝，代理返回 403，审计落 denied。
	status, body := relayProxyCall(t, env, proxyBase+"?target=/svc/a/b/c/d&service=http")
	if status == 200 || !strings.Contains(body, "denied") {
		t.Fatalf("default deny proxy status=%d body=%s", status, body)
	}
	repo := dao.NewRelayOpenEventRepository()
	waitAudit := func(what string, cond func([]*model.RelayOpenEvent) bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			rows, total, err := repo.List(context.Background(), dao.RelayOpenEventFilter{ProjectID: env.project.ID})
			if err == nil && cond(rows) {
				return
			}
			_ = total
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("audit condition not met: %s", what)
	}
	waitAudit("denied row", func(rows []*model.RelayOpenEvent) bool {
		return len(rows) == 1 && rows[0].Result == "denied" && rows[0].NodeID == "/svc/a" && rows[0].Bytes == 0
	})

	// 创建 allow 规则后：代理成功返回 fake D 的 HTTP 响应，审计记录 ok+bytes。
	_, code, msg, _ = relayPerform(t, env.h, http.MethodPost,
		"/api/v1/projects/"+itoa(env.project.ID)+"/relay/acl",
		aclJSON(t, map[string]any{"source_prefix": "/svc/a", "target_prefix": "/svc/a/b/c/d",
			"services": []string{"http"}, "action": "allow", "enabled": true}))
	if code != 0 {
		t.Fatalf("create allow rule code=%d msg=%s", code, msg)
	}
	var okStatus int
	var okBody string
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		okStatus, okBody = relayProxyCall(t, env, proxyBase+"?target=/svc/a/b/c/d&service=http")
		if okStatus == 200 && strings.Contains(okBody, "hello-from-d") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if okStatus != 200 || !strings.Contains(okBody, "hello-from-d") {
		t.Fatalf("allowed proxy status=%d body=%q", okStatus, okBody)
	}
	waitAudit("ok row with bytes", func(rows []*model.RelayOpenEvent) bool {
		if len(rows) < 2 {
			return false
		}
		r := rows[0]
		return r.Result == "ok" && r.Target == "/svc/a/b/c/d" && r.Service == "http" && r.Bytes > 0
	})

	// deny 规则优先。
	_, code, _, _ = relayPerform(t, env.h, http.MethodPost,
		"/api/v1/projects/"+itoa(env.project.ID)+"/relay/acl",
		aclJSON(t, map[string]any{"source_prefix": "/svc/a", "target_prefix": "/svc/a/b/c/d",
			"services": []string{"http"}, "action": "deny", "enabled": true}))
	if code != 0 {
		t.Fatal("create deny rule failed")
	}
	status, body = relayProxyCall(t, env, proxyBase+"?target=/svc/a/b/c/d&service=http")
	if status == 200 {
		t.Fatalf("deny rule did not block proxy: %s", body)
	}

	// 热重载：禁用配置 → 代理不可用；重新启用 → 恢复。
	cfgBody["enabled"] = false
	_, code, msg, _ = relayPerform(t, env.h, http.MethodPut, ingressBase, aclJSON(t, cfgBody))
	if code != 0 {
		t.Fatalf("disable ingress code=%d msg=%s", code, msg)
	}
	status, body = relayProxyCall(t, env, proxyBase+"?target=/svc/a/b/c/d&service=http")
	if status == 200 {
		t.Fatalf("disabled ingress still proxied: %s", body)
	}
	cfgBody["enabled"] = true
	_, code, msg, _ = relayPerform(t, env.h, http.MethodPut, ingressBase, aclJSON(t, cfgBody))
	if code != 0 {
		t.Fatalf("re-enable ingress code=%d msg=%s", code, msg)
	}
	// 删除 deny 规则后验证热重载重新启用的入口恢复代理。
	_, _, _, listData := relayPerform(t, env.h, http.MethodGet, "/api/v1/projects/"+itoa(env.project.ID)+"/relay/acl", "")
	if list, ok := listData["list"].([]any); ok {
		for _, item := range list {
			m, _ := item.(map[string]any)
			if m["action"] == "deny" {
				relayPerform(t, env.h, http.MethodDelete, "/api/v1/relay/acl/"+itoa(uint64(m["id"].(float64))), "")
			}
		}
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		status, body = relayProxyCall(t, env, proxyBase+"?target=/svc/a/b/c/d&service=http")
		if status == 200 && strings.Contains(body, "hello-from-d") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status != 200 || !strings.Contains(body, "hello-from-d") {
		t.Fatalf("re-enabled ingress proxy status=%d body=%q", status, body)
	}
	// 清理：停掉入口 goroutine。
	cfgBody["enabled"] = false
	relayPerform(t, env.h, http.MethodPut, ingressBase, aclJSON(t, cfgBody))
}

func TestRelayIngressListenFailureRollsBack(t *testing.T) {
	env := newRelayEnvWithConfig(t, func(cfg *conf.Config) {
		cfg.Relay.IngressEnabled = true
	})
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/ingress"
	cfgBody := map[string]any{
		"enabled": true, "node_id": "/svc/ing", "listen": "127.0.0.1:0",
		"links": []map[string]any{}, "tls": map[string]any{},
	}
	_, code, msg, _ := relayPerform(t, env.h, http.MethodPut, base, aclJSON(t, cfgBody))
	if code != 0 {
		t.Fatalf("put initial ingress config code=%d msg=%s", code, msg)
	}
	t.Cleanup(func() {
		cfgBody["enabled"] = false
		relayPerform(t, env.h, http.MethodPut, base, aclJSON(t, cfgBody))
	})
	// 占用一个端口，模拟保存配置时监听绑定失败。
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	cfgBody["listen"] = blocker.Addr().String()
	_, code, msg, _ = relayPerform(t, env.h, http.MethodPut, base, aclJSON(t, cfgBody))
	if code == 0 || !strings.Contains(msg, "apply relay ingress config") {
		t.Fatalf("listen conflict should fail: code=%d msg=%s", code, msg)
	}
	// 失败后配置应回滚为原 listen 且旧入口恢复可用。
	_, code, msg, data := relayPerform(t, env.h, http.MethodGet, base, "")
	if code != 0 {
		t.Fatalf("get ingress after rollback code=%d msg=%s", code, msg)
	}
	ing, _ := data["ingress"].(map[string]any)
	if ing == nil || ing["listen"] != "127.0.0.1:0" || ing["node_id"] != "/svc/ing" || ing["enabled"] != true {
		t.Fatalf("rollback did not restore previous config: %+v", data["ingress"])
	}
	proxy := base + "/proxy/health?target=/svc/ing/x&service=http"
	status, body := relayProxyCall(t, env, proxy)
	if status == 200 {
		t.Fatalf("proxy unexpectedly succeeded after rollback: %s", body)
	}
	if !strings.Contains(body, "no route") && !strings.Contains(body, "not configured") && !strings.Contains(body, "unavailable") {
		t.Fatalf("proxy after rollback should fail with no route/unavailable, got status=%d body=%s", status, body)
	}
}

func TestRelayIngressCreateListenFailureDoesNotPersist(t *testing.T) {
	env := newRelayEnvWithConfig(t, func(cfg *conf.Config) {
		cfg.Relay.IngressEnabled = true
	})
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/ingress"
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	cfgBody := map[string]any{
		"enabled": true, "node_id": "/svc/new", "listen": blocker.Addr().String(),
		"links": []map[string]any{}, "tls": map[string]any{},
	}
	_, code, msg, _ := relayPerform(t, env.h, http.MethodPut, base, aclJSON(t, cfgBody))
	if code == 0 || !strings.Contains(msg, "apply relay ingress config") {
		t.Fatalf("listen conflict should fail: code=%d msg=%s", code, msg)
	}
	_, code, msg, data := relayPerform(t, env.h, http.MethodGet, base, "")
	if code != 0 {
		t.Fatalf("get ingress after failed create code=%d msg=%s", code, msg)
	}
	ing, _ := data["ingress"].(map[string]any)
	if ing == nil || ing["enabled"] != false || ing["node_id"] != "" || ing["id"] != float64(0) {
		t.Fatalf("failed create should not persist config: %+v", data["ingress"])
	}
}

func TestRelayIngressDisabledByDefault(t *testing.T) {
	env := newRelayEnv(t)
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/ingress"
	_, code, msg, _ := relayPerform(t, env.h, http.MethodGet, base, "")
	if code == 0 || !strings.Contains(msg, "disabled") {
		t.Fatalf("disabled ingress GET code=%d msg=%q", code, msg)
	}
	_, _, _, listData := relayPerform(t, env.h, http.MethodGet, "/api/v1/projects/"+itoa(env.project.ID)+"/relay/nodes", "")
	if listData["ingress_enabled"] != false {
		t.Fatalf("ingress_enabled flag = %v", listData["ingress_enabled"])
	}
	rec := ut.PerformRequest(env.h.Engine, http.MethodGet,
		"/api/v1/projects/"+itoa(env.project.ID)+"/relay/ingress/proxy/health?target=/a&service=http", nil)
	if rec.Code == 200 {
		t.Fatalf("disabled proxy unexpectedly returned 200")
	}
}
