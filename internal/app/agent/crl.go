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
// CRL 由数据库中的吊销记录签名生成，缓存 30 秒，避免每次握手都重新签名。
type CRLVerifier struct {
	svc  *Service
	mu   sync.Mutex
	list *x509.RevocationList
	at   time.Time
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
	if v.list != nil && time.Since(v.at) < 30*time.Second {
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
	return crl, nil
}
