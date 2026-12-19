package agent

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestCachedCRLCacheAndGeneration issue #102：/api/v1/agent-ca/crl 的进程内
// 缓存——命中窗口内返回同一份 PEM；吊销代际变化立即重建；无 CA 报错。
func TestCachedCRLCacheAndGeneration(t *testing.T) {
	certFile, keyFile, _ := writeTestCA(t)
	svc := newTestService(t, time.Minute)
	svc.certs, svc.certErr = NewCertIssuer(certFile, keyFile, 2*time.Hour)
	if svc.certErr != nil {
		t.Fatalf("issuer: %v", svc.certErr)
	}
	ctx := context.Background()

	if _, err := svc.CachedCRL(ctx); err != nil {
		t.Fatalf("cached crl #1: %v", err)
	}
	// 命中：窗口内第二次调用直接回缓存（把缓存条目替换成哨兵值验证不再重建）。
	svc.crlHTTP.mu.Lock()
	svc.crlHTTP.pem = []byte("cached-sentinel")
	svc.crlHTTP.mu.Unlock()
	second, err := svc.CachedCRL(ctx)
	if err != nil {
		t.Fatalf("cached crl #2: %v", err)
	}
	if !bytes.Equal(second, []byte("cached-sentinel")) {
		t.Fatal("within TTL window the cached PEM must be served as-is")
	}

	// 代际变化：立即重建（吊销/轮换动作 bump 代际 → 缓存失效）。
	svc.bumpCertGeneration()
	third, err := svc.CachedCRL(ctx)
	if err != nil {
		t.Fatalf("cached crl #3: %v", err)
	}
	if bytes.Equal(third, []byte("cached-sentinel")) {
		t.Fatal("generation bump must invalidate the cached CRL")
	}
	if !bytes.Contains(third, []byte("BEGIN X509 CRL")) {
		t.Fatalf("rebuilt CRL should be a PEM CRL, got %q", third[:40])
	}

	// TTL 过期：同样重建（把时间戳回填到窗口之外）。
	svc.crlHTTP.mu.Lock()
	svc.crlHTTP.pem = []byte("stale-sentinel")
	svc.crlHTTP.at = time.Now().Add(-crlHTTPCacheTTL - time.Second)
	svc.crlHTTP.mu.Unlock()
	fourth, err := svc.CachedCRL(ctx)
	if err != nil {
		t.Fatalf("cached crl #4: %v", err)
	}
	if bytes.Equal(fourth, []byte("stale-sentinel")) {
		t.Fatal("expired cache entry must be rebuilt")
	}
}

// TestCachedCRLWithoutCA issue #102：未配置签发 CA 时报业务错（与直查一致），
// 失败不写缓存。
func TestCachedCRLWithoutCA(t *testing.T) {
	svc := newTestService(t, time.Minute)
	if _, err := svc.CachedCRL(context.Background()); err == nil {
		t.Fatal("CRL without CA must fail")
	}
	if svc.crlHTTP.pem != nil {
		t.Fatal("failed build must not be cached")
	}
}
