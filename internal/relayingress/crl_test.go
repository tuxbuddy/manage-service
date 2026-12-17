package relayingress

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePEMFile(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	raw := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func makeTestPKI(t *testing.T) (dir, caFile, certFile, keyFile string, caCert *x509.Certificate, caKey ed25519.PrivateKey, leaf *x509.Certificate) {
	t.Helper()
	dir = t.TempDir()
	now := time.Now()
	caPub, caPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caKey = caPriv
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay-test-ca"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caPub, caPriv)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	leafPub, leafPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	uri, _ := url.Parse("relay:///svc/a/b")
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: "relay:/svc/a/b"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		URIs: []*url.URL{uri},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafPub, caPriv)
	if err != nil {
		t.Fatalf("leaf cert: %v", err)
	}
	leaf, err = x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	leafKeyDER, err := x509.MarshalPKCS8PrivateKey(leafPriv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	caFile = filepath.Join(dir, "ca.crt")
	certFile = filepath.Join(dir, "cert.crt")
	keyFile = filepath.Join(dir, "cert.key")
	writePEMFile(t, caFile, "CERTIFICATE", caDER)
	writePEMFile(t, certFile, "CERTIFICATE", leafDER)
	writePEMFile(t, keyFile, "PRIVATE KEY", leafKeyDER)
	return
}

func writeTestCRL(t *testing.T, path string, caCert *x509.Certificate, caKey ed25519.PrivateKey, revoked []*big.Int) {
	t.Helper()
	now := time.Now()
	tmpl := &x509.RevocationList{
		Number: big.NewInt(now.UnixNano()), ThisUpdate: now.Add(-time.Minute), NextUpdate: now.Add(time.Hour),
	}
	for _, serial := range revoked {
		tmpl.RevokedCertificateEntries = append(tmpl.RevokedCertificateEntries, x509.RevocationListEntry{
			SerialNumber: serial, RevocationTime: now.Add(-time.Minute),
		})
	}
	der, err := x509.CreateRevocationList(rand.Reader, tmpl, caCert, caKey)
	if err != nil {
		t.Fatalf("create crl: %v", err)
	}
	writePEMFile(t, path, "X509 CRL", der)
}

func TestNodeCRLRejectsRevokedPeer(t *testing.T) {
	dir, caFile, certFile, keyFile, caCert, caKey, leaf := makeTestPKI(t)
	crlFile := filepath.Join(dir, "crl.pem")
	writeTestCRL(t, crlFile, caCert, caKey, []*big.Int{leaf.SerialNumber})
	cfg := Config{
		NodeID: "/svc/a", Listen: "127.0.0.1:0",
		TLS: TLSConfig{CAFile: caFile, CertFile: certFile, KeyFile: keyFile, VerifyIdentity: true, CRLFile: crlFile},
	}
	node, err := New(cfg, Options{})
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	err = node.verifyPeer(nil, leaf, "/svc/a/b")
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("revoked peer err = %v", err)
	}
	writeTestCRL(t, crlFile, caCert, caKey, nil)
	node2, err := New(cfg, Options{})
	if err != nil {
		t.Fatalf("new node valid crl: %v", err)
	}
	if err := node2.verifyPeer(nil, leaf, "/svc/a/b"); err != nil {
		t.Fatalf("valid peer rejected: %v", err)
	}
	if err := node2.verifyPeer(nil, leaf, "/svc/a/c"); err == nil {
		t.Fatal("identity mismatch accepted")
	}
}

func TestNodeCRLInvalidFailsClosed(t *testing.T) {
	dir, caFile, certFile, keyFile, _, _, _ := makeTestPKI(t)
	crlFile := filepath.Join(dir, "bad-crl.pem")
	if err := os.WriteFile(crlFile, []byte("not a crl"), 0o600); err != nil {
		t.Fatalf("write bad crl: %v", err)
	}
	cfg := Config{
		NodeID: "/svc/a", Listen: "127.0.0.1:0",
		TLS: TLSConfig{CAFile: caFile, CertFile: certFile, KeyFile: keyFile, CRLFile: crlFile},
	}
	if _, err := New(cfg, Options{}); err == nil || !strings.Contains(err.Error(), "CRL") {
		t.Fatalf("invalid CRL should fail closed, err = %v", err)
	}
}
