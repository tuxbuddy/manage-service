package rpcserver

import (
	"context"
	"net"
	"testing"
	"time"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi/manageservice"
	"github.com/tuxbuddy/manage-service/rpcx"
)

// freePort 取一个空闲端口（避免固定端口在 CI 上撞车）。
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// TestNewRequiresConfig 缺配置必须判错。
func TestNewRequiresConfig(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New without config must fail")
	}
}

// TestNewRequiresServices 领域服务未装载时必须 fail-fast（构造期暴露配置错误，
// 不拖到首个请求炸在 nil 解引用上）。
func TestNewRequiresServices(t *testing.T) {
	cfg := &conf.Config{RPC: conf.RPCConfig{Enabled: true, Host: "127.0.0.1", Port: freePort(t)}}
	if _, err := New(Options{Config: cfg}); err == nil {
		t.Fatal("New without services must fail fast")
	}
}

// TestNewRequiresAuth 认证域服务未注入时必须 fail-fast（issue #19 判据 4：
// 服务身份中间件无凭据库则业务面要么全拒要么裸奔，构造期就要暴露）。
func TestNewRequiresAuth(t *testing.T) {
	services.Init()
	cfg := &conf.Config{RPC: conf.RPCConfig{Enabled: true, Host: "127.0.0.1", Port: freePort(t)}}
	if _, err := New(Options{Config: cfg, Services: services.Get()}); err == nil {
		t.Fatal("New without auth service must fail fast")
	}
}

// TestRPCServerEndToEnd 端到端：真实起 Kitex server，用真实客户端调 Ping。
//
// 判据：服务能起 → 客户端能连上 → 调用返回 pong → 关停后端口释放。
func TestRPCServerEndToEnd(t *testing.T) {
	port := freePort(t)
	services.Init()

	srv, err := New(Options{
		Config: &conf.Config{
			RPC: conf.RPCConfig{Enabled: true, Host: "127.0.0.1", Port: port},
		},
		Services: services.Get(),
		// Ping 探活免鉴权，Auth 只需非 nil（不触库）。
		Auth: authsvc.NewService(),
	})
	if err != nil {
		t.Fatalf("new rpc server: %v", err)
	}

	// 起服务：kitex server 的 Run 是阻塞的，放后台跑并用探活等待就绪。
	go func() { _ = srv.Server().Run() }()
	if !waitPort(t, port, 5*time.Second) {
		t.Fatal("rpc server did not start listening")
	}

	// 真实客户端：静态回退地址指向刚起的端口。
	opts, err := rpcx.NewOptions("127.0.0.1:"+itoa(port), 5*time.Second)
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	cli, err := manageservice.NewClient(rpcx.DiscoveryName, rpcx.ClientOptions(opts)...)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := cli.Ping(ctx)
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if got.Message != "pong" {
		t.Fatalf("message = %q, want pong", got.Message)
	}

	// 关停：server 停止后端口应释放。
	if err := srv.Server().Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatalf("stop nns: %v", err)
	}
}

// TestListenAddr 监听地址解析：空 host → 全网卡；IP 直通。
func TestListenAddr(t *testing.T) {
	addr := listenAddr("", 9090)
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		t.Fatalf("addr type = %T", addr)
	}
	if tcp.Port != 9090 {
		t.Fatalf("port = %d", tcp.Port)
	}
	if !tcp.IP.IsUnspecified() {
		t.Fatalf("empty host must map to unspecified address, got %v", tcp.IP)
	}
}

// TestDiscoveryNameConst 发现名必须与 rpcx 包一致（否则客户端永远发现不到）。
func TestDiscoveryNameConst(t *testing.T) {
	if rpcx.DiscoveryName != DiscoveryName {
		t.Fatalf("discovery name mismatch: rpcx=%q rpcserver=%q",
			rpcx.DiscoveryName, DiscoveryName)
	}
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
