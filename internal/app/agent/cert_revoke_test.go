// cert_revoke_test.go issue #30：客户端证书吊销/续签面——状态可查、吊销
// 幂等且入 CRL、blocked 节点 TLS 层即时拒绝（代际失效 CRL 缓存）、续签规则。
package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// withAgentMTLSCA 配置签发 CA（NewService 构造期读取，须在 newTestService
// 之前调用），结束时还原 conf。
func withAgentMTLSCA(t *testing.T) {
	t.Helper()
	certFile, keyFile, _ := writeTestCA(t)
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Agent: conf.AgentConfig{
		MTLSCAFile: certFile, MTLSCAKeyFile: keyFile, MTLSCertTTLHours: 2,
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
}

// mustRegisterWithCert 注册节点并返回含客户端证书的注册结果。
func mustRegisterWithCert(t *testing.T, svc *Service, ctx context.Context) *RegisterResult {
	t.Helper()
	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if len(result.ClientCertPEM) == 0 {
		t.Fatal("register must issue client certificate when CA is configured")
	}
	return result
}

// parseLeafCert 解析签发的客户端证书 PEM。
func parseLeafCert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("certificate PEM has no block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return cert
}

// TestCertificateStatusAndRevokeIdempotent 判据 1/3：状态可查（CA 配置态、
// 序列号、有效期、吊销态）；吊销幂等且序列号进入 CRL；越权 403；吊销后
// 仍 allowed 的节点可续签换新证书（恢复路径）。
func TestCertificateStatusAndRevokeIdempotent(t *testing.T) {
	withAgentMTLSCA(t)
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	superadmin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}
	plainUser := &model.User{ID: 2, Username: "alice"}

	result := mustRegisterWithCert(t, svc, ctx)
	agentID := result.Agent.ID

	// 可查：CA 已配置、证书活跃、序列号与有效期非空。
	st, err := svc.CertificateStatus(ctx, superadmin, agentID)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !st.CAConfigured || st.Serial == "" || !st.Active || st.Revoked {
		t.Fatalf("status = %+v, want configured active cert", st)
	}
	if st.NotAfter == nil || !st.NotAfter.After(time.Now()) {
		t.Fatalf("not_after = %v, want future expiry", st.NotAfter)
	}

	// 越权：普通用户不可见未分配节点的证书状态，更不可吊销。
	if _, err := svc.CertificateStatus(ctx, plainUser, agentID); err == nil {
		t.Fatal("plain user must not read certificate status")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}
	if _, err := svc.RevokeCertificate(ctx, plainUser, agentID); err == nil {
		t.Fatal("plain user must not revoke certificate")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}
	// 未知节点 404。
	if _, err := svc.RevokeCertificate(ctx, superadmin, 999999); err == nil {
		t.Fatal("unknown agent must 404")
	} else {
		assertBizError(t, err, apperrors.CodeNotFound)
	}

	// 吊销：状态翻转，序列号不变。
	st2, err := svc.RevokeCertificate(ctx, superadmin, agentID)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if !st2.Revoked || st2.Active || st2.RevokedAt == nil {
		t.Fatalf("status after revoke = %+v, want revoked inactive", st2)
	}
	if st2.Serial != st.Serial {
		t.Fatalf("serial changed on revoke: %q -> %q", st.Serial, st2.Serial)
	}

	// 幂等：重复吊销成功且 revoked_at 不变。
	st3, err := svc.RevokeCertificate(ctx, superadmin, agentID)
	if err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	if st3.RevokedAt == nil || !st3.RevokedAt.Equal(*st2.RevokedAt) {
		t.Fatalf("revoked_at = %v, want unchanged %v", st3.RevokedAt, st2.RevokedAt)
	}

	// 吊销即入 CRL：序列号出现在吊销列表里。
	crlPEM, err := svc.CRL(ctx)
	if err != nil {
		t.Fatalf("crl: %v", err)
	}
	block, _ := pem.Decode(crlPEM)
	if block == nil {
		t.Fatal("CRL PEM has no block")
	}
	crl, err := x509.ParseRevocationList(block.Bytes)
	if err != nil {
		t.Fatalf("parse CRL: %v", err)
	}
	want := new(big.Int)
	if _, ok := want.SetString(st.Serial, 16); !ok {
		t.Fatalf("serial %q is not hex", st.Serial)
	}
	found := false
	for _, entry := range crl.RevokedCertificateEntries {
		if entry.SerialNumber.Cmp(want) == 0 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("revoked serial %s not present in CRL", st.Serial)
	}

	// 恢复路径：节点仍 allowed，续签换发新证书（新序列号、重新活跃）。
	issued, err := svc.IssueCert(ctx, agentID)
	if err != nil {
		t.Fatalf("renew after revoke: %v", err)
	}
	st4, err := svc.CertificateStatus(ctx, superadmin, agentID)
	if err != nil {
		t.Fatalf("status after renew: %v", err)
	}
	if !st4.Active || st4.Revoked || st4.Serial != issued.Serial || st4.Serial == st.Serial {
		t.Fatalf("status after renew = %+v, want new active serial %q", st4, issued.Serial)
	}
}

// TestBlockRevokesCertificateForTLSAdmission 判据 2：blocked 节点同时阻断
// 证书接入——自动吊销 + CRL 代际失效，同一枚证书在下一次 TLS 握手即被拒绝
// （不等 30 秒缓存窗口）；blocked 节点续签被拒。
func TestBlockRevokesCertificateForTLSAdmission(t *testing.T) {
	withAgentMTLSCA(t)
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	result := mustRegisterWithCert(t, svc, ctx)
	agentID := result.Agent.ID
	leaf := parseLeafCert(t, result.ClientCertPEM)
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}

	// 吊销前：同一枚证书 TLS 校验放行（缓存 CRL 不含该序列号）。
	verifier := NewCRLVerifier(svc)
	if err := verifier.VerifyConnection(state); err != nil {
		t.Fatalf("active cert must pass TLS check: %v", err)
	}

	// blocked：自动吊销证书（UpdateStatus 既有语义）+ 代际失效缓存。
	if _, err := svc.UpdateStatus(ctx, agentID, model.AgentStatusBlocked); err != nil {
		t.Fatalf("block: %v", err)
	}

	// 下一次握手即拒绝——复用同一 verifier（缓存已因代际变化重建）。
	err := verifier.VerifyConnection(state)
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("blocked agent cert TLS check = %v, want revoked error", err)
	}
	// 重建后的 CRL 持续拒绝。
	if err := verifier.VerifyConnection(state); err == nil {
		t.Fatal("second check must keep rejecting revoked cert")
	}

	// blocked 节点续签被拒（IssueCert 的准入状态检查）。
	if _, err := svc.IssueCert(ctx, agentID); err == nil {
		t.Fatal("blocked agent must not renew certificate")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}
}

// TestCertificateStatusWithoutCA 未配置签发 CA：状态可查（CAConfigured=false、
// 无序列号），吊销返回明确错误。
func TestCertificateStatusWithoutCA(t *testing.T) {
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })

	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	superadmin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}

	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if len(result.ClientCertPEM) != 0 {
		t.Fatal("no CA configured: register must not issue client certificate")
	}

	st, err := svc.CertificateStatus(ctx, superadmin, result.Agent.ID)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.CAConfigured || st.Serial != "" || st.Active || st.Revoked {
		t.Fatalf("status = %+v, want empty unconfigured state", st)
	}
	if _, err := svc.RevokeCertificate(ctx, superadmin, result.Agent.ID); err == nil {
		t.Fatal("revoke without CA must fail with clear error")
	} else {
		assertBizError(t, err, apperrors.CodeBadRequest)
	}
}
