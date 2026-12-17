package relayingress

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func fakeChildServe(t *testing.T, conn net.Conn, nodeID string, expectHello bool) {
	t.Helper()
	if expectHello {
		var hello Hello
		if err := readFrame(conn, &hello); err != nil {
			t.Errorf("read hello: %v", err)
			_ = conn.Close()
			return
		}
		if err := writeFrame(conn, HelloAck{V: ProtocolVersion, OK: true, NodeID: nodeID}); err != nil {
			t.Errorf("write hello ack: %v", err)
			_ = conn.Close()
			return
		}
	} else {
		var hello Hello
		if err := readFrame(conn, &hello); err != nil {
			t.Errorf("read hello inbound: %v", err)
			_ = conn.Close()
			return
		}
		if err := writeFrame(conn, HelloAck{V: ProtocolVersion, OK: true, NodeID: nodeID}); err != nil {
			t.Errorf("write hello ack inbound: %v", err)
			_ = conn.Close()
			return
		}
	}
	sess, err := yamux.Server(conn, yamuxConfig())
	if err != nil {
		t.Errorf("yamux server: %v", err)
		_ = conn.Close()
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
			var req OpenRequest
			if err := readFrame(st, &req); err != nil {
				return
			}
			if err := writeFrame(st, OpenResponse{V: ProtocolVersion, OK: true}); err != nil {
				return
			}
			_, _ = st.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
		}(stream)
	}
}

func TestNodeDialViaOutboundLink(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go fakeChildServe(t, conn, "/svc/a/b/c/d", true)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node, err := New(Config{
		NodeID: "/svc/a", OpenTimeout: time.Second,
		Links: []Link{{PeerID: "/svc/a/b/c/d", Addr: ln.Addr().String(), Dial: "self"}},
	}, Options{})
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = node.Run(ctx) }()
	defer func() { cancel(); <-done }()

	var conn net.Conn
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c, derr := node.Dial(context.Background(), "/svc/a/b/c/d", "http")
		if derr == nil {
			conn = c
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if conn == nil {
		t.Fatal("dial via outbound link did not succeed")
	}
	req := []byte("GET / HTTP/1.0\r\n\r\n")
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("write request: %v", err)
	}
	body, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil || len(body) == 0 {
		t.Fatalf("read response body=%q err=%v", body, err)
	}
	if _, err := node.Dial(context.Background(), "/svc/a/no-such", "http"); CodeOf(err) != ErrCodeNoRoute {
		t.Fatalf("no route err = %v", err)
	}
}

func TestNodeDialViaInboundChild(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node, err := New(Config{NodeID: "/svc", Listen: addr, OpenTimeout: time.Second}, Options{})
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = node.Run(ctx) }()
	defer func() { cancel(); <-done }()
	// 等监听就绪
	var child net.Conn
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		child, err = net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if child == nil {
		t.Fatal("relay ingress listen not ready")
	}
	if err := writeFrame(child, Hello{V: ProtocolVersion, NodeID: "/svc/b", Role: "relay"}); err != nil {
		t.Fatalf("write child hello: %v", err)
	}
	var ack HelloAck
	if err := readFrame(child, &ack); err != nil || !ack.OK || ack.NodeID != "/svc" {
		t.Fatalf("child hello ack=%+v err=%v", ack, err)
	}
	sess, err := yamux.Client(child, yamuxConfig())
	if err != nil {
		t.Fatalf("child yamux: %v", err)
	}
	defer sess.Close()
	go func() {
		for {
			stream, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go func(st *yamux.Stream) {
				defer st.Close()
				var req OpenRequest
				if err := readFrame(st, &req); err != nil {
					return
				}
				if err := writeFrame(st, OpenResponse{V: ProtocolVersion, OK: true}); err != nil {
					return
				}
				_, _ = st.Write([]byte("hello-child"))
			}(stream)
		}
	}()
	var conn net.Conn
	for time.Now().Before(deadline) {
		c, derr := node.Dial(context.Background(), "/svc/b", "http")
		if derr == nil {
			conn = c
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if conn == nil {
		t.Fatal("dial via inbound child failed")
	}
	data, _ := io.ReadAll(conn)
	_ = conn.Close()
	if string(data) != "hello-child" {
		t.Fatalf("response = %q", data)
	}
}
