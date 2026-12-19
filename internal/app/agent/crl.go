package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"sync"
	"time"
)

// crlHTTPCacheTTL 是 /api/v1/agent-ca/crl HTTP 面的进程内缓存时长
// （issue #102）：该端点在鉴权豁免名单里，relay 节点每 30 秒拉一次——
// 不缓存就是每 30 秒一轮无界的 ListRevoked + 全量 CRL 签名。30 秒缓存 +
// 代际比对（certGeneration）：吊销/轮换动作 bump 代际后立即重建，生效
// 延迟与 mTLS 握手侧 CRLVerifier 同口径。
const crlHTTPCacheTTL = 30 * time.Second

// crlResponseCache CRL PEM 的缓存条目（Service 持有，进程内单份）。
type crlResponseCache struct {
	mu  sync.Mutex
	pem []byte
	at  time.Time
	gen uint64
}

// CRLVerifier 在 mTLS 握手时校验客户端证书是否已被吊销。
// CRL 由数据库中的吊销记录签名生成，缓存 30 秒，避免每次握手都重新签名；
// 缓存同时按 Service.certGeneration 代际失效（issue #30）——blocked/吊销
// 动作发生后的下一次握手即重建 CRL，不等 30 秒窗口。
type CRLVerifier struct {
	svc  *Service
	mu   sync.Mutex
	list *x509.RevocationList
	at   time.Time
	gen  uint64
}

func NewCRLVerifier(svc *Service) *CRLVerifier {
	return &CRLVerifier{svc: svc}
}

func (v *CRLVerifier) VerifyConnection(state tls.ConnectionState) error {
	if len(state.PeerCertificates) == 0 {
		return nil
	}
	if v.svc == nil || v.svc.certs == nil {
		return nil
	}
	crl, err := v.current()
	if err != nil {
		return err
	}
	if err := crl.CheckSignatureFrom(v.svc.certs.CACert()); err != nil {
		return fmt.Errorf("verify CRL signature: %w", err)
	}
	serial := state.PeerCertificates[0].SerialNumber
	for _, entry := range crl.RevokedCertificateEntries {
		if entry.SerialNumber.Cmp(serial) == 0 {
			return errors.New("agent certificate has been revoked")
		}
	}
	return nil
}

func (v *CRLVerifier) current() (*x509.RevocationList, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	gen := v.svc.certGeneration()
	// 代际未变且未到 30 秒窗口：直接用缓存（握手常态零签名开销）；
	// 代际变化（blocked / 证书吊销 / 轮换）立即重建，不等窗口过期。
	if v.list != nil && v.gen == gen && time.Since(v.at) < 30*time.Second {
		return v.list, nil
	}
	pemData, err := v.svc.CRL(context.Background())
	if err != nil {
		if v.list != nil {
			return v.list, nil
		}
		return nil, fmt.Errorf("load agent CRL: %w", err)
	}
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, errors.New("CRL contains no PEM block")
	}
	crl, err := x509.ParseRevocationList(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CRL: %w", err)
	}
	v.list = crl
	v.at = time.Now()
	v.gen = gen
	return crl, nil
}

// CachedCRL 返回 CRL PEM（HTTP 面 /api/v1/agent-ca/crl 专用，issue #102）：
// 30 秒进程内缓存 + 证书吊销代际比对。CA 未配置 / 构建失败时回落直查
// （失败不缓存，下一请求重试）。
func (s *Service) CachedCRL(ctx context.Context) ([]byte, error) {
	c := &s.crlHTTP
	c.mu.Lock()
	defer c.mu.Unlock()
	gen := s.certGeneration()
	if c.pem != nil && c.gen == gen && time.Since(c.at) < crlHTTPCacheTTL {
		return c.pem, nil
	}
	pemData, err := s.CRL(ctx)
	if err != nil {
		return nil, err
	}
	c.pem = pemData
	c.at = time.Now()
	c.gen = gen
	return c.pem, nil
}
