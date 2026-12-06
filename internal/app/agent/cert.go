package agent

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"time"
)

const defaultCertTTL = 365 * 24 * time.Hour

// CertIssuer 用配置的 CA 为注册 agent 签发客户端证书（CN=agent_id）。
type CertIssuer struct {
	caCert *x509.Certificate
	caKey  crypto.Signer
	caPEM  []byte
	ttl    time.Duration
}

// IssuedCert 是签发结果。
type IssuedCert struct {
	CertPEM   []byte
	KeyPEM    []byte
	CAPEM     []byte
	Serial    string
	NotBefore time.Time
	NotAfter  time.Time
}

// NewCertIssuer 从 PEM 文件加载 CA 证书与私钥。
func NewCertIssuer(certFile, keyFile string, ttl time.Duration) (*CertIssuer, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("read agent CA certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("read agent CA key: %w", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("agent CA certificate file contains no CERTIFICATE")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse agent CA certificate: %w", err)
	}
	if !caCert.IsCA {
		return nil, errors.New("agent CA certificate is not a CA")
	}
	caKey, err := parsePrivateKey(keyPEM)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = defaultCertTTL
	}
	return &CertIssuer{caCert: caCert, caKey: caKey, caPEM: certPEM, ttl: ttl}, nil
}

// Issue 签发 CN=<agentID> 的客户端证书；agent 后续 mTLS 请求用它绑定身份。
func (i *CertIssuer) Issue(agentID uint64) (*IssuedCert, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   strconv.FormatUint(agentID, 10),
			Organization: []string{"manage-agent"},
		},
		NotBefore:   now.Add(-5 * time.Minute),
		NotAfter:    now.Add(i.ttl),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, i.caCert, &key.PublicKey, i.caKey)
	if err != nil {
		return nil, fmt.Errorf("sign agent certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return &IssuedCert{
		CertPEM:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:    pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		CAPEM:     i.caPEM,
		Serial:    serial.Text(16),
		NotBefore: template.NotBefore,
		NotAfter:  template.NotAfter,
	}, nil
}

// CAPEM 返回 CA 证书 PEM。
func (i *CertIssuer) CAPEM() []byte { return i.caPEM }

// CACert 返回 CA 证书。
func (i *CertIssuer) CACert() *x509.Certificate { return i.caCert }

// SignCRL 用 CA 私钥签发吊销列表。serial 为十进制字符串的十六进制。
func (i *CertIssuer) SignCRL(revoked []x509.RevocationListEntry, nextUpdate time.Time) ([]byte, error) {
	if nextUpdate.IsZero() {
		nextUpdate = time.Now().Add(24 * time.Hour)
	}
	template := &x509.RevocationList{
		Number:                    big.NewInt(time.Now().UnixNano()),
		ThisUpdate:                time.Now().Add(-time.Minute),
		NextUpdate:                nextUpdate,
		RevokedCertificateEntries: revoked,
	}
	der, err := x509.CreateRevocationList(rand.Reader, template, i.caCert, i.caKey)
	if err != nil {
		return nil, fmt.Errorf("sign CRL: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der}), nil
}

func parsePrivateKey(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("agent CA key file contains no PEM block")
	}
	switch block.Type {
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS8 CA key: %w", err)
		}
		signer, ok := key.(crypto.Signer)
		if !ok {
			return nil, errors.New("agent CA key is not a signer")
		}
		return signer, nil
	case "RSA PRIVATE KEY":
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse RSA CA key: %w", err)
		}
		return key, nil
	case "EC PRIVATE KEY":
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse EC CA key: %w", err)
		}
		return key, nil
	default:
		return nil, fmt.Errorf("unsupported CA key PEM type %q", block.Type)
	}
}
