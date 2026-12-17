package relayingress

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"
)

// crlChecker 按文件 mtime/size 惰性重载 CRL，并在每次握手前校验对端证书序列号
// 未出现在吊销列表（CRL 文件缺失/非法/签名不匹配/过期均 fail-closed）。
type crlChecker struct {
	path string
	ca   *x509.Certificate

	mu      sync.Mutex
	crl     *x509.RevocationList
	modTime time.Time
	size    int64
}

func newCRLChecker(path string, ca *x509.Certificate) (*crlChecker, error) {
	if ca == nil {
		return nil, fmt.Errorf("CRL verification requires a CA certificate")
	}
	checker := &crlChecker{path: strings.TrimSpace(path), ca: ca}
	if err := checker.reloadLocked(); err != nil {
		return nil, err
	}
	return checker, nil
}

func (c *crlChecker) reloadLocked() error {
	info, err := os.Stat(c.path)
	if err != nil {
		return fmt.Errorf("stat CRL file: %w", err)
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return fmt.Errorf("read CRL file: %w", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "X509 CRL" {
		return fmt.Errorf("CRL file %s contains no X509 CRL PEM block", c.path)
	}
	crl, err := x509.ParseRevocationList(block.Bytes)
	if err != nil {
		return fmt.Errorf("parse CRL: %w", err)
	}
	if err := crl.CheckSignatureFrom(c.ca); err != nil {
		return fmt.Errorf("verify CRL signature: %w", err)
	}
	if !crl.NextUpdate.IsZero() && time.Now().After(crl.NextUpdate) {
		return fmt.Errorf("CRL nextUpdate %s is in the past", crl.NextUpdate.UTC().Format(time.RFC3339))
	}
	c.crl = crl
	c.modTime = info.ModTime()
	c.size = info.Size()
	return nil
}

func (c *crlChecker) check(cert *x509.Certificate) error {
	if cert == nil {
		return fmt.Errorf("peer certificate is missing")
	}
	rl, err := c.snapshot()
	if err != nil {
		return err
	}
	if crlHasSerial(rl, cert.SerialNumber) {
		return fmt.Errorf("peer certificate serial %s is revoked", cert.SerialNumber.Text(16))
	}
	return nil
}

// snapshot 返回当前有效 CRL：按文件 mtime/size 惰性重载，并始终校验
// nextUpdate 未过期（即使文件未变化，过期后也 fail-closed）。
func (c *crlChecker) snapshot() (*x509.RevocationList, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, err := os.Stat(c.path)
	if err != nil {
		return nil, fmt.Errorf("stat CRL file: %w", err)
	}
	if c.crl == nil || !info.ModTime().Equal(c.modTime) || info.Size() != c.size {
		if err := c.reloadLocked(); err != nil {
			return nil, err
		}
	}
	if c.crl == nil {
		return nil, fmt.Errorf("CRL is not loaded")
	}
	if !c.crl.NextUpdate.IsZero() && time.Now().After(c.crl.NextUpdate) {
		return nil, fmt.Errorf("CRL nextUpdate %s is in the past", c.crl.NextUpdate.UTC().Format(time.RFC3339))
	}
	return c.crl, nil
}

func crlHasSerial(crl *x509.RevocationList, serial *big.Int) bool {
	if crl == nil || serial == nil {
		return false
	}
	for _, entry := range crl.RevokedCertificateEntries {
		if entry.SerialNumber != nil && entry.SerialNumber.Cmp(serial) == 0 {
			return true
		}
	}
	return false
}
