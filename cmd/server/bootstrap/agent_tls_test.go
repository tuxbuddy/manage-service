// agent_tls_test.go issue #34：agent 专用监听器的 TLS/mTLS 装配——
// 未配置返回 nil（明文）、证书缺配对报错、装上后 TLS1.2 + 客户端 CA/CRL 校验挂载。
package bootstrap

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	"github.com/tuxbuddy/manage-service/internal/conf"
)

// writeTestAgentCerts 生成 CA + 客户端证书 PEM 三件套（cert/key/ca）。
func writeTestAgentCerts(t *testing.T) (certFile, keyFile, caFile string) {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-agent-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("sign ca: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen leaf key: %v", err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "1"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caTemplate, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("sign leaf: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	writePEM := func(name, blockType string, der []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	certFile = writePEM("agent.crt", "CERTIFICATE", leafDER)
	keyFile = writePEM("agent.key", "EC PRIVATE KEY", keyDER)
	caFile = writePEM("ca.pem", "CERTIFICATE", caDER)
	return certFile, keyFile, caFile
}

// TestBuildAgentTLS TLS 装配矩阵：未配置 = 明文（nil）；证书缺配对 fail-fast；
// 装上后 MinVersion TLS1.2；配客户端 CA 时挂 CRL 校验（mTLS 准入）。
func TestBuildAgentTLS(t *testing.T) {
	certFile, keyFile, caFile := writeTestAgentCerts(t)

	t.Run("unset returns nil for plaintext", func(t *testing.T) {
		tlsCfg, err := buildAgentTLS(conf.AgentConfig{}, agentapp.NewCRLVerifier(nil))
		if err != nil {
			t.Fatalf("empty config error: %v", err)
		}
		if tlsCfg != nil {
			t.Fatal("empty config must keep plaintext (nil tls.Config)")
		}
	})

	t.Run("cert without key errors", func(t *testing.T) {
		if _, err := buildAgentTLS(conf.AgentConfig{TLSCertFile: certFile}, nil); err == nil {
			t.Fatal("cert without key must fail fast")
		}
	})

	t.Run("key without cert errors", func(t *testing.T) {
		if _, err := buildAgentTLS(conf.AgentConfig{TLSKeyFile: keyFile}, nil); err == nil {
			t.Fatal("key without cert must fail fast")
		}
	})

	t.Run("client CA without server cert errors", func(t *testing.T) {
		if _, err := buildAgentTLS(conf.AgentConfig{ClientCAFile: caFile}, nil); err == nil {
			t.Fatal("client CA without server cert must fail fast")
		}
	})

	t.Run("cert and key enable TLS1.2", func(t *testing.T) {
		tlsCfg, err := buildAgentTLS(conf.AgentConfig{TLSCertFile: certFile, TLSKeyFile: keyFile},
			agentapp.NewCRLVerifier(nil))
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if tlsCfg == nil {
			t.Fatal("cert+key must enable TLS")
		}
		if tlsCfg.MinVersion != tls.VersionTLS12 {
			t.Fatalf("MinVersion = %x, want TLS1.2", tlsCfg.MinVersion)
		}
		if tlsCfg.ClientCAs != nil {
			t.Fatal("no client CA configured: ClientCAs must stay nil")
		}
		if tlsCfg.VerifyConnection != nil {
			t.Fatal("no client CA: CRL verifier must not be wired")
		}
	})

	t.Run("client CA wires mTLS verification with CRL", func(t *testing.T) {
		tlsCfg, err := buildAgentTLS(conf.AgentConfig{
			TLSCertFile: certFile, TLSKeyFile: keyFile, ClientCAFile: caFile,
		}, agentapp.NewCRLVerifier(nil))
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if tlsCfg.ClientCAs == nil {
			t.Fatal("client CA pool must be loaded")
		}
		if tlsCfg.VerifyConnection == nil {
			t.Fatal("CRL verifier must be wired when client CA is configured")
		}
		// 提供即校验（首装注册允许无证书，强制由 RequireAgentCertMatch 决定）。
		if tlsCfg.ClientAuth != tls.VerifyClientCertIfGiven {
			t.Fatalf("ClientAuth = %v, want VerifyClientCertIfGiven", tlsCfg.ClientAuth)
		}
		// 无客户端证书的连接（注册首装）CRL 校验放行。
		if err := tlsCfg.VerifyConnection(tls.ConnectionState{}); err != nil {
			t.Fatalf("no peer cert must pass CRL check: %v", err)
		}
	})

	t.Run("bad cert file errors", func(t *testing.T) {
		if _, err := buildAgentTLS(conf.AgentConfig{
			TLSCertFile: filepath.Join(t.TempDir(), "missing.crt"), TLSKeyFile: keyFile,
		}, nil); err == nil {
			t.Fatal("missing cert file must fail")
		}
	})
}
