package relayingress

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	keepAliveInterval = 15 * time.Second
	dialBackoffMin    = 1 * time.Second
	dialBackoffMax    = 5 * time.Second
)

// TLSConfig 是入口节点的 mTLS 配置（三项同时配置才启用；legacy 明文仅限测试/内网）。
type TLSConfig struct {
	CAFile         string `json:"ca_file" yaml:"ca_file"`
	CertFile       string `json:"cert_file" yaml:"cert_file"`
	KeyFile        string `json:"key_file" yaml:"key_file"`
	ServerName     string `json:"server_name" yaml:"server_name"`
	VerifyIdentity bool   `json:"verify_identity" yaml:"verify_identity"`
	// CRLFile 是可选的 PEM CRL 路径；配置后握手与周期巡检校验对端证书未被吊销
	// （文件缺失/非法/签名不匹配/过期 fail-closed，与 relay 插件一致）。
	CRLFile string `json:"crl_file" yaml:"crl_file,omitempty"`
}

// Link 是到对端节点的隧道链路。
type Link struct {
	PeerID string `json:"peer_id" yaml:"peer_id"`
	Addr   string `json:"addr" yaml:"addr"`
	Dial   string `json:"dial" yaml:"dial"`
}

// Config 是入口节点配置。
type Config struct {
	NodeID      string        `json:"node_id" yaml:"node_id"`
	Listen      string        `json:"listen" yaml:"listen"`
	Links       []Link        `json:"links" yaml:"links"`
	TLS         TLSConfig     `json:"tls" yaml:"tls"`
	HopLimit    int           `json:"hop_limit" yaml:"hop_limit"`
	OpenTimeout time.Duration `json:"-" yaml:"-"`
}

// Logger 是入口节点最小日志接口（与 service 的日志器兼容）。
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

type nopLogger struct{}

func (nopLogger) Info(string, ...any) {}
func (nopLogger) Warn(string, ...any) {}

// nodeLogger 在日志参数前追加 node_id，便于多项目入口排查。
type nodeLogger struct {
	base   Logger
	nodeID string
}

func (l nodeLogger) Info(msg string, args ...any) {
	l.base.Info(msg, append([]any{"node_id", l.nodeID}, args...)...)
}

func (l nodeLogger) Warn(msg string, args ...any) {
	l.base.Warn(msg, append([]any{"node_id", l.nodeID}, args...)...)
}

// Options 是可选依赖。
type Options struct {
	Logger Logger
	// Ready 在 Run 完成监听绑定后收到启动结果（nil 表示已就绪，否则为监听/TLS 启动错误）。
	// 调用方应传入带缓冲(1)的 channel；重复/无人接收时通知会被丢弃。
	Ready chan<- error
}

type peerSession struct {
	nodeID    string
	sess      *yamux.Session
	conn      net.Conn
	peerCert  *x509.Certificate
	isParent  bool
	closeOnce sync.Once
}

func (p *peerSession) close() {
	p.closeOnce.Do(func() {
		_ = p.sess.Close()
		_ = p.conn.Close()
	})
}

// Node 是 manage-service 进程内的 relay 入口节点（父/入口角色，向外打开 OPEN 流）。
type Node struct {
	cfg   Config
	log   Logger
	ready chan<- error

	tlsServer *tls.Config
	tlsBase   *tls.Config
	caCert    *x509.Certificate
	crl       *crlChecker

	ctxMu  sync.RWMutex
	ctx    context.Context
	cancel context.CancelFunc

	wg        sync.WaitGroup
	listeners []net.Listener
	closed    atomic.Bool

	mu              sync.Mutex
	children        map[string]*peerSession
	parent          *peerSession
	parentGroupWait sync.WaitGroup
}

// NodeID 返回入口节点自身的层级前缀。
func (n *Node) NodeID() string { return n.cfg.NodeID }

// New 构造入口节点并校验配置/TLS 材料（不监听、不拨号，Run 才启动）。
func New(cfg Config, opts Options) (*Node, error) {
	if strings.TrimSpace(cfg.NodeID) == "" {
		return nil, fmt.Errorf("relay ingress node_id is required")
	}
	if err := validatePrefix(cfg.NodeID); err != nil {
		return nil, fmt.Errorf("relay ingress node_id: %w", err)
	}
	if strings.TrimSpace(cfg.Listen) == "" && len(cfg.Links) == 0 {
		return nil, fmt.Errorf("relay ingress requires listen or links")
	}
	if cfg.Listen != "" {
		if err := validateHostPort(cfg.Listen); err != nil {
			return nil, fmt.Errorf("relay ingress listen: %w", err)
		}
	}
	for i, link := range cfg.Links {
		if err := validatePrefix(link.PeerID); err != nil {
			return nil, fmt.Errorf("links[%d].peer_id: %w", i, err)
		}
		if strings.TrimSpace(link.PeerID) == strings.TrimSpace(cfg.NodeID) {
			return nil, fmt.Errorf("links[%d].peer_id must differ from ingress node_id", i)
		}
		dial := strings.TrimSpace(link.Dial)
		if dial == "" {
			dial = "self"
		}
		if dial != "self" && dial != "peer" {
			return nil, fmt.Errorf("links[%d].dial must be self or peer", i)
		}
		if dial == "self" {
			if err := validateHostPort(link.Addr); err != nil {
				return nil, fmt.Errorf("links[%d].addr: %w", i, err)
			}
		}
	}
	if strings.TrimSpace(cfg.Listen) == "" {
		hasDial := false
		for _, link := range cfg.Links {
			if strings.TrimSpace(link.Dial) == "" || strings.TrimSpace(link.Dial) == "self" {
				hasDial = true
				break
			}
		}
		if !hasDial {
			return nil, fmt.Errorf("relay ingress requires listen or at least one dial=self link")
		}
	}
	if cfg.HopLimit <= 0 {
		cfg.HopLimit = 16
	}
	if cfg.OpenTimeout <= 0 {
		cfg.OpenTimeout = 5 * time.Second
	}
	log := opts.Logger
	if log == nil {
		log = nopLogger{}
	}
	n := &Node{
		cfg: cfg, log: nodeLogger{base: log, nodeID: cfg.NodeID},
		ready: opts.Ready, children: make(map[string]*peerSession),
	}
	if err := n.initTLS(); err != nil {
		return nil, err
	}
	return n, nil
}

func (n *Node) initTLS() error {
	tlsCfg := n.cfg.TLS
	set := []string{strings.TrimSpace(tlsCfg.CAFile), strings.TrimSpace(tlsCfg.CertFile), strings.TrimSpace(tlsCfg.KeyFile)}
	count := 0
	for _, item := range set {
		if item != "" {
			count++
		}
	}
	crlFile := strings.TrimSpace(tlsCfg.CRLFile)
	if count == 0 {
		if tlsCfg.VerifyIdentity {
			return fmt.Errorf("tls.verify_identity requires tls.ca_file, cert_file and key_file")
		}
		if crlFile != "" {
			return fmt.Errorf("tls.crl_file requires tls.ca_file, cert_file and key_file")
		}
		return nil
	}
	if count != 3 {
		return fmt.Errorf("tls: ca_file, cert_file and key_file must all be set (mTLS)")
	}
	cert, err := tls.LoadX509KeyPair(tlsCfg.CertFile, tlsCfg.KeyFile)
	if err != nil {
		return fmt.Errorf("load relay ingress keypair: %w", err)
	}
	caPEM, err := os.ReadFile(tlsCfg.CAFile)
	if err != nil {
		return fmt.Errorf("read relay ingress ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("relay ingress ca file has no valid certificate")
	}
	block, _ := pem.Decode(caPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return fmt.Errorf("relay ingress ca file contains no CERTIFICATE")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("parse relay ingress ca: %w", err)
	}
	n.caCert = caCert
	n.tlsServer = &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
	}
	n.tlsBase = &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		RootCAs: pool, ServerName: strings.TrimSpace(tlsCfg.ServerName),
	}
	if crlFile != "" {
		checker, err := newCRLChecker(crlFile, caCert)
		if err != nil {
			return fmt.Errorf("relay ingress CRL: %w", err)
		}
		n.crl = checker
	}
	return nil
}

// Run 启动监听与出站链路，阻塞直到 ctx 取消。
func (n *Node) notifyReady(err error) {
	if n.ready == nil {
		return
	}
	select {
	case n.ready <- err:
	default:
	}
}

func (n *Node) runContext() context.Context {
	n.ctxMu.RLock()
	defer n.ctxMu.RUnlock()
	return n.ctx
}

func (n *Node) Run(ctx context.Context) error {
	if n.closed.Load() {
		err := fmt.Errorf("relay ingress node already closed")
		n.notifyReady(err)
		return err
	}
	runCtx, runCancel := context.WithCancel(ctx)
	n.ctxMu.Lock()
	n.ctx, n.cancel = runCtx, runCancel
	n.ctxMu.Unlock()
	defer runCancel()
	var lns []net.Listener
	if n.cfg.Listen != "" {
		ln, err := net.Listen("tcp", n.cfg.Listen)
		if err != nil {
			err = fmt.Errorf("relay ingress listen %s: %w", n.cfg.Listen, err)
			n.notifyReady(err)
			return err
		}
		lns = append(lns, ln)
	}
	n.listeners = lns
	for _, ln := range lns {
		n.wg.Add(1)
		go n.acceptLoop(ln)
	}
	for _, link := range n.cfg.Links {
		dial := strings.TrimSpace(link.Dial)
		if dial != "" && dial != "self" {
			continue
		}
		n.wg.Add(1)
		go n.dialLoop(link)
	}
	if n.crl != nil {
		n.wg.Add(1)
		go n.crlWatchLoop(runCtx)
	}
	n.notifyReady(nil)
	<-runCtx.Done()
	n.shutdown()
	return nil
}

func (n *Node) shutdown() {
	if !n.closed.CompareAndSwap(false, true) {
		return
	}
	n.ctxMu.RLock()
	cancel := n.cancel
	n.ctxMu.RUnlock()
	if cancel != nil {
		cancel()
	}
	for _, ln := range n.listeners {
		if ln != nil {
			_ = ln.Close()
		}
	}
	n.mu.Lock()
	parent := n.parent
	n.parent = nil
	children := make([]*peerSession, 0, len(n.children))
	for _, ps := range n.children {
		children = append(children, ps)
	}
	n.children = map[string]*peerSession{}
	n.mu.Unlock()
	if parent != nil {
		parent.close()
	}
	for _, ps := range children {
		ps.close()
	}
	n.wg.Wait()
}

func (n *Node) acceptLoop(ln net.Listener) {
	defer n.wg.Done()
	ctx := n.runContext()
	for {
		raw, err := ln.Accept()
		if err != nil {
			if n.closed.Load() || (ctx != nil && ctx.Err() != nil) {
				return
			}
			continue
		}
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			n.serveInbound(raw)
		}()
	}
}

func (n *Node) serveInbound(raw net.Conn) {
	conn := raw
	var peerCert *x509.Certificate
	if n.tlsServer != nil {
		tconn := tls.Server(raw, n.tlsServer)
		parentCtx := n.runContext()
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		hctx, cancel := context.WithTimeout(parentCtx, n.openTimeout())
		err := tconn.HandshakeContext(hctx)
		cancel()
		if err != nil {
			_ = raw.Close()
			return
		}
		conn = tconn
		if state := tconn.ConnectionState(); len(state.PeerCertificates) > 0 {
			peerCert = state.PeerCertificates[0]
		}
	}
	peerID, err := n.handshakeListener(conn, peerCert)
	if err != nil {
		_ = conn.Close()
		return
	}
	sess, err := yamux.Server(conn, yamuxConfig())
	if err != nil {
		_ = conn.Close()
		return
	}
	peerIsParent := strictAncestor(peerID, n.cfg.NodeID)
	n.runSession(conn, sess, peerID, peerIsParent, peerCert)
}

func (n *Node) handshakeListener(conn net.Conn, peerCert *x509.Certificate) (string, error) {
	_ = conn.SetDeadline(time.Now().Add(n.openTimeout()))
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	var hello Hello
	if err := readFrame(conn, &hello); err != nil {
		return "", fmt.Errorf("read hello: %w", err)
	}
	if hello.V != ProtocolVersion {
		_ = writeFrame(conn, HelloAck{V: ProtocolVersion, OK: false, Error: "unsupported protocol version"})
		return "", fmt.Errorf("unsupported protocol version %d", hello.V)
	}
	peerID := strings.TrimSpace(hello.NodeID)
	if !strictAncestor(peerID, n.cfg.NodeID) && !strictAncestor(n.cfg.NodeID, peerID) {
		_ = writeFrame(conn, HelloAck{V: ProtocolVersion, OK: false, Error: "unrelated node prefix"})
		return "", fmt.Errorf("unrelated peer node_id %q", peerID)
	}
	if err := n.verifyPeer(conn, peerCert, peerID); err != nil {
		_ = writeFrame(conn, HelloAck{V: ProtocolVersion, OK: false, Error: err.Error()})
		return "", err
	}
	if err := writeFrame(conn, HelloAck{V: ProtocolVersion, OK: true, NodeID: n.cfg.NodeID}); err != nil {
		return "", err
	}
	return peerID, nil
}

func (n *Node) dialLoop(link Link) {
	defer n.wg.Done()
	ctx := n.runContext()
	backoff := dialBackoffMin
	for {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := n.runDialLink(link)
		if ctx != nil && ctx.Err() != nil {
			return
		}
		if err != nil {
			n.log.Warn("relay ingress link down", "peer", link.PeerID, "addr", link.Addr, "err", err)
		}
		if time.Since(started) > time.Minute {
			backoff = dialBackoffMin
		} else {
			backoff *= 2
			if backoff > dialBackoffMax {
				backoff = dialBackoffMax
			}
		}
		jitter := time.Duration(mrand.Int64N(int64(backoff/2) + 1))
		timer := time.NewTimer(backoff + jitter)
		var done <-chan struct{}
		if ctx != nil {
			done = ctx.Done()
		}
		select {
		case <-done:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (n *Node) runDialLink(link Link) error {
	ctx := n.runContext()
	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, cancel := context.WithTimeout(ctx, n.openTimeout())
	defer cancel()
	d := net.Dialer{Timeout: n.openTimeout(), KeepAlive: keepAliveInterval}
	raw, err := d.DialContext(dialCtx, "tcp", link.Addr)
	if err != nil {
		return err
	}
	conn := raw
	var peerCert *x509.Certificate
	if n.tlsBase != nil {
		tcfg := n.tlsBase.Clone()
		if tcfg.ServerName == "" {
			host, _, _ := net.SplitHostPort(link.Addr)
			tcfg.ServerName = host
		}
		tconn := tls.Client(raw, tcfg)
		if err := tconn.HandshakeContext(dialCtx); err != nil {
			_ = raw.Close()
			return fmt.Errorf("tls handshake: %w", err)
		}
		conn = tconn
		if state := tconn.ConnectionState(); len(state.PeerCertificates) > 0 {
			peerCert = state.PeerCertificates[0]
		}
	}
	peerID, err := n.handshakeDialer(conn, link, peerCert)
	if err != nil {
		_ = conn.Close()
		return err
	}
	sess, err := yamux.Client(conn, yamuxConfig())
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("yamux client: %w", err)
	}
	peerIsParent := strictAncestor(peerID, n.cfg.NodeID)
	n.runSession(conn, sess, peerID, peerIsParent, peerCert)
	return nil
}

func (n *Node) handshakeDialer(conn net.Conn, link Link, peerCert *x509.Certificate) (string, error) {
	_ = conn.SetDeadline(time.Now().Add(n.openTimeout()))
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	hello := Hello{V: ProtocolVersion, NodeID: n.cfg.NodeID, Role: "relay", Version: "relay-service/1.0"}
	if err := writeFrame(conn, hello); err != nil {
		return "", fmt.Errorf("write hello: %w", err)
	}
	var ack HelloAck
	if err := readFrame(conn, &ack); err != nil {
		return "", fmt.Errorf("read hello ack: %w", err)
	}
	if ack.V != ProtocolVersion || !ack.OK {
		return "", fmt.Errorf("handshake rejected: %s", ack.Error)
	}
	if link.PeerID != "" && ack.NodeID != link.PeerID {
		return "", fmt.Errorf("unexpected peer node_id %q (want %q)", ack.NodeID, link.PeerID)
	}
	if !strictAncestor(ack.NodeID, n.cfg.NodeID) && !strictAncestor(n.cfg.NodeID, ack.NodeID) {
		return "", fmt.Errorf("unrelated peer node_id %q", ack.NodeID)
	}
	if err := n.verifyPeer(conn, peerCert, ack.NodeID); err != nil {
		return "", err
	}
	return ack.NodeID, nil
}

func (n *Node) verifyPeer(conn net.Conn, peerCert *x509.Certificate, expectedNodeID string) error {
	if n.crl == nil && !n.cfg.TLS.VerifyIdentity {
		return nil
	}
	if n.tlsServer == nil {
		return fmt.Errorf("peer certificate verification requires TLS")
	}
	if peerCert == nil {
		return fmt.Errorf("peer certificate is missing")
	}
	if n.crl != nil {
		if err := n.crl.check(peerCert); err != nil {
			return err
		}
	}
	if n.cfg.TLS.VerifyIdentity {
		return verifyRelayCertIdentity(peerCert, expectedNodeID)
	}
	return nil
}

func verifyRelayCertIdentity(cert *x509.Certificate, expected string) error {
	if cert == nil {
		return fmt.Errorf("peer certificate is missing")
	}
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return fmt.Errorf("expected peer node_id is empty")
	}
	candidates := make([]string, 0, 2)
	for _, u := range cert.URIs {
		if u == nil || !strings.EqualFold(u.Scheme, "relay") {
			continue
		}
		var candidate string
		switch {
		case u.Opaque != "":
			candidate = u.Opaque
		case u.Host != "":
			candidate = "/" + u.Host + u.Path
		default:
			candidate = u.Path
		}
		candidate = strings.TrimSpace(candidate)
		if candidate != "" {
			candidates = append(candidates, candidate)
		}
	}
	cn := strings.TrimSpace(cert.Subject.CommonName)
	if strings.HasPrefix(cn, "relay:") {
		rest := strings.TrimPrefix(cn, "relay:")
		rest = strings.TrimPrefix(rest, "//")
		if rest != "" {
			candidates = append(candidates, rest)
		}
	}
	if len(candidates) == 0 {
		return fmt.Errorf("peer certificate has no relay node identity (want %q)", expected)
	}
	for _, candidate := range candidates {
		if candidate != expected {
			return fmt.Errorf("peer certificate node identity %q does not match expected %q", candidate, expected)
		}
	}
	return nil
}

func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = keepAliveInterval
	cfg.LogOutput = io.Discard
	// yamux 默认 AcceptBacklog=256，入口/子节点单会话高并发流会触发 RST；
	// 提升接收缓冲承载 1k 并发 stream（manage#20）。
	cfg.AcceptBacklog = 4096
	return cfg
}

func (n *Node) runSession(conn net.Conn, sess *yamux.Session, peerID string, peerIsParent bool, peerCert *x509.Certificate) {
	ps := &peerSession{nodeID: peerID, sess: sess, conn: conn, peerCert: peerCert, isParent: peerIsParent}
	if peerIsParent {
		n.mu.Lock()
		old := n.parent
		n.parent = ps
		n.mu.Unlock()
		if old != nil && old != ps {
			old.close()
		}
	} else {
		n.mu.Lock()
		old := n.children[peerID]
		n.children[peerID] = ps
		n.mu.Unlock()
		if old != nil && old != ps {
			old.close()
		}
	}
	defer func() {
		n.mu.Lock()
		if peerIsParent {
			if n.parent == ps {
				n.parent = nil
			}
		} else if n.children[peerID] == ps {
			delete(n.children, peerID)
		}
		n.mu.Unlock()
		ps.close()
		n.log.Info("relay ingress tunnel closed", "peer", peerID, "direction", directionLabel(peerIsParent))
	}()
	n.log.Info("relay ingress tunnel established", "peer", peerID, "direction", directionLabel(peerIsParent))
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	ctx := n.runContext()
	go func() {
		var done <-chan struct{}
		if ctx != nil {
			done = ctx.Done()
		}
		select {
		case <-done:
			ps.close()
		case <-stopWatch:
		}
	}()
	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			return
		}
		go n.rejectStream(stream)
	}
}

func directionLabel(peerIsParent bool) string {
	if peerIsParent {
		return "upstream(parent)"
	}
	return "downstream(child)"
}

func (n *Node) crlWatchLoop(ctx context.Context) {
	defer n.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.enforcePeerCRL()
		}
	}
}

// enforcePeerCRL 周期复查既有会话的对端证书：对端证书被吊销或 CRL 不可用/
// 过期时主动断开会话（fail-closed），迫使对端用当前证书重新握手。
func (n *Node) enforcePeerCRL() {
	if n.crl == nil {
		return
	}
	type sessionEntry struct {
		peerID string
		ps     *peerSession
		cert   *x509.Certificate
	}
	n.mu.Lock()
	sessions := make([]sessionEntry, 0, len(n.children)+1)
	if n.parent != nil {
		sessions = append(sessions, sessionEntry{peerID: n.parent.nodeID, ps: n.parent, cert: n.parent.peerCert})
	}
	for id, ps := range n.children {
		sessions = append(sessions, sessionEntry{peerID: id, ps: ps, cert: ps.peerCert})
	}
	n.mu.Unlock()
	rl, err := n.crl.snapshot()
	if err != nil {
		n.log.Warn("relay ingress CRL unavailable; closing peer sessions", "err", err)
		for _, s := range sessions {
			s.ps.close()
		}
		return
	}
	for _, s := range sessions {
		if s.cert == nil || s.ps.sess.IsClosed() {
			continue
		}
		if crlHasSerial(rl, s.cert.SerialNumber) {
			n.log.Warn("relay ingress closing session with revoked peer certificate",
				"peer", s.peerID, "serial", s.cert.SerialNumber.Text(16))
			s.ps.close()
		}
	}
}

func (n *Node) rejectStream(stream *yamux.Stream) {
	defer stream.Close()
	_ = stream.SetWriteDeadline(time.Now().Add(n.openTimeout()))
	_ = writeFrame(stream, OpenResponse{V: ProtocolVersion, OK: false, Error: ErrCodeDenied,
		Message: "data streams may only be opened from parent to child"})
	_ = stream.SetWriteDeadline(time.Time{})
}

func (n *Node) matchChild(target string) *peerSession {
	n.mu.Lock()
	defer n.mu.Unlock()
	var best *peerSession
	for id, ps := range n.children {
		if ps.sess.IsClosed() {
			delete(n.children, id)
			continue
		}
		if !IsPrefix(id, target) {
			continue
		}
		if best == nil || len(id) > len(best.nodeID) {
			best = ps
		}
	}
	return best
}

// Dial 通过中继网络向 target 节点的 service 打开一条 OPEN 流。
func (n *Node) Dial(ctx context.Context, target, service string) (net.Conn, error) {
	return n.DialWithTrace(ctx, target, service, newTraceID())
}

// DialWithTrace 与 Dial 相同，但由调用方指定 OPEN 审计 trace_id（manage-service#83）。
func (n *Node) DialWithTrace(ctx context.Context, target, service, traceID string) (net.Conn, error) {
	runCtx := n.runContext()
	if n.closed.Load() || runCtx == nil || runCtx.Err() != nil {
		return nil, &RelayError{Code: ErrCodeUnreachable, Message: "relay ingress is not running"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	target = strings.TrimSpace(target)
	service = strings.TrimSpace(service)
	if target == "" || service == "" {
		return nil, &RelayError{Code: ErrCodeBadRequest, Message: "target and service are required"}
	}
	if target == n.cfg.NodeID {
		return nil, &RelayError{Code: ErrCodeDenied, Message: "relay ingress does not expose local services"}
	}
	child := n.matchChild(target)
	if child == nil {
		return nil, &RelayError{Code: ErrCodeNoRoute, Message: fmt.Sprintf("no route to %s", target)}
	}
	openTimeout := n.openTimeout()
	stream, err := openStreamTimeout(child.sess, openTimeout)
	if err != nil {
		return nil, &RelayError{Code: ErrCodeUnreachable, Message: "next hop tunnel closed"}
	}
	if strings.TrimSpace(traceID) == "" {
		traceID = newTraceID()
	}
	req := OpenRequest{
		V: ProtocolVersion, Target: target, Service: service,
		TraceID: traceID, Origin: n.cfg.NodeID, Hops: n.cfg.HopLimit,
	}
	if deadline, ok := ctx.Deadline(); ok {
		req.Deadline = deadline.UnixMilli()
	}
	stopCancel := make(chan struct{})
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = stream.Close()
			case <-stopCancel:
			}
		}()
	}
	deadline := time.Now().Add(openTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = stream.SetDeadline(deadline)
	if err := writeFrame(stream, req); err != nil {
		close(stopCancel)
		_ = stream.Close()
		return nil, &RelayError{Code: ErrCodeUnreachable, Message: fmt.Sprintf("write open request: %v", err)}
	}
	var resp OpenResponse
	if err := readFrame(stream, &resp); err != nil {
		close(stopCancel)
		_ = stream.Close()
		if ctx.Err() != nil {
			return nil, &RelayError{Code: ErrCodeDeadline, Message: ctx.Err().Error()}
		}
		return nil, &RelayError{Code: ErrCodeUnreachable, Message: fmt.Sprintf("open response: %v", err)}
	}
	close(stopCancel)
	_ = stream.SetDeadline(time.Time{})
	if !resp.OK {
		_ = stream.Close()
		code := normalizeCode(resp.Error)
		return nil, &RelayError{Code: code, Message: resp.Message}
	}
	return stream, nil
}

func normalizeCode(code string) string {
	switch code {
	case ErrCodeNoRoute, ErrCodeDenied, ErrCodeUnreachable, ErrCodeDeadline, ErrCodeLoop, ErrCodeBusy, ErrCodeBadRequest:
		return code
	default:
		if strings.TrimSpace(code) == "" {
			return ErrCodeUnreachable
		}
		return ErrCodeBadRequest
	}
}

func openStreamTimeout(sess *yamux.Session, timeout time.Duration) (*yamux.Stream, error) {
	if sess.IsClosed() {
		return nil, fmt.Errorf("session closed")
	}
	type result struct {
		stream *yamux.Stream
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		stream, err := sess.OpenStream()
		ch <- result{stream: stream, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.stream, r.err
	case <-timer.C:
		go func() {
			if r := <-ch; r.stream != nil {
				_ = r.stream.Close()
			}
		}()
		return nil, fmt.Errorf("open stream timeout")
	}
}

func (n *Node) openTimeout() time.Duration {
	if n.cfg.OpenTimeout > 0 {
		return n.cfg.OpenTimeout
	}
	return 5 * time.Second
}

// NewTraceID 生成 OPEN 审计 trace_id。
func NewTraceID() string { return newTraceID() }

func newTraceID() string {
	var buf [8]byte
	if _, err := cryptorand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func validatePrefix(prefix string) error {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return errors.New("prefix is required")
	}
	if prefix == "/" {
		return nil
	}
	if !strings.HasPrefix(prefix, "/") {
		return errors.New("prefix must start with /")
	}
	if strings.HasSuffix(prefix, "/") || strings.Contains(prefix, "//") {
		return errors.New("prefix must not contain empty segment")
	}
	for _, seg := range strings.Split(prefix[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid segment %q", seg)
		}
		for _, r := range seg {
			if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') &&
				!(r >= '0' && r <= '9') && r != '.' && r != '_' && r != '-' {
				return fmt.Errorf("invalid character %q in segment %q", r, seg)
			}
		}
	}
	return nil
}

func validateHostPort(addr string) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("address is required")
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return fmt.Errorf("invalid host:port %q", addr)
	}
	return nil
}
