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
