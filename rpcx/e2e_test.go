package rpcx

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/cloudwego/kitex/server"
	"github.com/oekit/nns"
	nnsnacos "github.com/oekit/nns/nacos"
	"github.com/oekit/registry"
	nacospkg "github.com/oekit/registry/nacos"
	"github.com/oekit/tracing/traceid"

	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi/manageservice"
)

// stubHandler 是进程内假 rpcx 服务端的最小实现：Ping 回 pong 并把
// handler 侧观察到的 trace_id 写进 traceCh（供透传断言），其余方法不可达。
type stubHandler struct {
	traceCh chan string
}

func (h *stubHandler) Ping(ctx context.Context) (*manageapi.PingResult_, error) {
	select {
	case h.traceCh <- traceid.FromContext(ctx):
	default:
	}
	return &manageapi.PingResult_{Message: "pong"}, nil
}

func (h *stubHandler) GetAgent(context.Context, *manageapi.GetAgentReq) (*manageapi.GetAgentResp, error) {
	return nil, errors.New("not implemented")
}

func (h *stubHandler) ObserveAgents(context.Context, *manageapi.ObserveAgentsReq) (*manageapi.ObserveAgentsResp, error) {
	return nil, errors.New("not implemented")
}

func (h *stubHandler) ListAgents(context.Context, *manageapi.ListAgentsReq) (*manageapi.ListAgentsResp, error) {
	return nil, errors.New("not implemented")
}

func (h *stubHandler) RunCommand(context.Context, *manageapi.RunCommandReq) (*manageapi.RunCommandResp, error) {
	return nil, errors.New("not implemented")
}

func (h *stubHandler) GetCommandAction(context.Context, *manageapi.GetCommandActionReq) (*manageapi.GetCommandActionResp, error) {
	return nil, errors.New("not implemented")
}

func (h *stubHandler) GetRepository(context.Context, *manageapi.GetRepositoryReq) (*manageapi.GetRepositoryResp, error) {
	return nil, errors.New("not implemented")
}

func (h *stubHandler) ListRepositoryTask(context.Context, *manageapi.ListRepositoryTaskReq) (*manageapi.ListRepositoryTaskResp, error) {
	return nil, errors.New("not implemented")
}

// freePort 取一个空闲 TCP 端口（先占后放，与 rpcserver 测试同款口径）。
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// waitPort 等待端口可建连（最多 timeout）。
func waitPort(t *testing.T, port int, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+itoa(port), 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// itoa 端口转字符串（避免为一个调用引入 strconv 依赖噪音）。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// startStubServer 起进程内假 rpcx 服务端（带 trace 恢复中间件），
// 返回监听端口与 handler 的 trace 观察通道。
func startStubServer(t *testing.T) (int, *stubHandler) {
	t.Helper()
	port := freePort(t)
	h := &stubHandler{traceCh: make(chan string, 1)}
	svr := manageservice.NewServer(h,
		server.WithServiceAddr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}),
		// 与 rpcserver 装配同款：服务端从 TTHeader 持久 metainfo 恢复 trace_id。
		server.WithMiddleware(ServerTraceMiddleware()),
	)
	go func() { _ = svr.Run() }()
	if !waitPort(t, port, 5*time.Second) {
		t.Fatal("stub rpcx server did not start listening")
	}
	t.Cleanup(func() { _ = svr.Stop() })
	return port, h
}

// TestStaticFallbackDial 静态直连梯级：无 NNS 时按 FallbackAddr 拨号 Ping。
func TestStaticFallbackDial(t *testing.T) {
	port, _ := startStubServer(t)

	opts, err := NewOptions("127.0.0.1:"+itoa(port), 5*time.Second)
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	cli, err := manageservice.NewClient(DiscoveryName, ClientOptions(opts)...)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := cli.Ping(ctx)
	if err != nil {
		t.Fatalf("ping via static fallback: %v", err)
	}
	if got.Message != "pong" {
		t.Fatalf("message = %q, want pong", got.Message)
	}
}

// TestNNSDiscoveryDial 发现梯级：NNS（mock 模式 + 静态实例短路）按发现名
// 解析实例后拨号 Ping——覆盖 discovery-name addressing 全链路。
func TestNNSDiscoveryDial(t *testing.T) {
	port, _ := startStubServer(t)

	nnsc := nnsnacos.New(nacospkg.Bootstrap{},
		nns.WithMockMode(true),
		nns.WithStaticInstance(DiscoveryName, []registry.Instance{{
			Service: DiscoveryName, IP: "127.0.0.1", Port: port,
		}}),
	)
	t.Cleanup(func() { _ = nnsc.Close(context.Background()) })

	opts, err := NewOptions("", 5*time.Second, WithNNS(nnsc.ServiceClient()))
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	cli, err := manageservice.NewClient(DiscoveryName, ClientOptions(opts)...)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := cli.Ping(ctx)
	if err != nil {
		t.Fatalf("ping via nns discovery: %v", err)
	}
	if got.Message != "pong" {
		t.Fatalf("message = %q, want pong", got.Message)
	}
}

// TestDiscoveryEmptyFallsBackToStatic 发现梯子的兜底级：NNS 已配置但
// 发现返回空/错（mock 模式无该服务实例）时，回落到 FallbackAddr 拨号成功。
func TestDiscoveryEmptyFallsBackToStatic(t *testing.T) {
	port, _ := startStubServer(t)

	// mock 模式、不给 DiscoveryName 配任何实例 → 发现空 → 必须走静态回退。
	nnsc := nnsnacos.New(nacospkg.Bootstrap{}, nns.WithMockMode(true))
	t.Cleanup(func() { _ = nnsc.Close(context.Background()) })

	opts, err := NewOptions("127.0.0.1:"+itoa(port), 5*time.Second,
		WithNNS(nnsc.ServiceClient()))
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	cli, err := manageservice.NewClient(DiscoveryName, ClientOptions(opts)...)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := cli.Ping(ctx)
	if err != nil {
		t.Fatalf("ping must succeed via static fallback when discovery empty: %v", err)
	}
	if got.Message != "pong" {
		t.Fatalf("message = %q, want pong", got.Message)
	}
}

// TestTraceIDCrossesBoundary 端到端：客户端 trace 中间件把 trace_id 下发
// （TTHeader 持久 metainfo），服务端 ServerTraceMiddleware 恢复进 ctx，
// handler 侧读到同一 trace_id——判据 4 的完整链路断言。
func TestTraceIDCrossesBoundary(t *testing.T) {
	port, h := startStubServer(t)

	opts, err := NewOptions("127.0.0.1:"+itoa(port), 5*time.Second)
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	cli, err := manageservice.NewClient(DiscoveryName, ClientOptions(opts)...)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	const want = "e2e-trace-abc123"
	ctx, cancel := context.WithTimeout(traceid.ContextWith(context.Background(), want), 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	select {
	case got := <-h.traceCh:
		if got != want {
			t.Fatalf("handler observed trace_id = %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not observe trace_id within 2s")
	}
}
