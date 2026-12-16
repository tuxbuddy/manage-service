package parity

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func writeRelayTestCA(t *testing.T) (string, string, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "relay-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(48 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal CA key: %v", err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "ca.crt")
	keyFile := filepath.Join(dir, "ca.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write CA cert: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write CA key: %v", err)
	}
	return certFile, keyFile, caCert
}

func parseBundleCertificate(t *testing.T, bundle map[string]any) (*x509.Certificate, *x509.Certificate) {
	t.Helper()
	certPEM, _ := bundle["cert_pem"].(string)
	caPEM, _ := bundle["ca_cert_pem"].(string)
	keyPEM, _ := bundle["key_pem"].(string)
	if certPEM == "" || caPEM == "" || keyPEM == "" {
		t.Fatalf("incomplete certificate bundle: %+v", bundle)
	}
	certBlock, _ := pem.Decode([]byte(certPEM))
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		t.Fatal("cert_pem is not a CERTIFICATE PEM")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	caBlock, _ := pem.Decode([]byte(caPEM))
	if caBlock == nil || caBlock.Type != "CERTIFICATE" {
		t.Fatal("ca_cert_pem is not a CERTIFICATE PEM")
	}
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	if err := cert.CheckSignatureFrom(caCert); err != nil {
		t.Fatalf("relay cert not signed by CA: %v", err)
	}
	if _, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM)); err != nil {
		t.Fatalf("cert/key pair invalid: %v", err)
	}
	return cert, caCert
}

func crlHasSerial(t *testing.T, serialHex string) bool {
	t.Helper()
	raw, err := S().Agent.CRL(context.Background())
	if err != nil {
		t.Fatalf("agent CRL: %v", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "X509 CRL" {
		t.Fatal("CRL is not PEM X509 CRL")
	}
	crl, err := x509.ParseRevocationList(block.Bytes)
	if err != nil {
		t.Fatalf("parse CRL: %v", err)
	}
	want := new(big.Int)
	want.SetString(serialHex, 16)
	for _, entry := range crl.RevokedCertificateEntries {
		if entry.SerialNumber != nil && entry.SerialNumber.Cmp(want) == 0 {
			return true
		}
	}
	return false
}

func TestRelayCertificateIssuanceDisabledByDefault(t *testing.T) {
	env := newRelayEnv(t)
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"

	body := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"手工节点","node_id":"/dc1/manual","enabled":false}`
	status, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, body)
	if status != 200 || code != 0 {
		t.Fatalf("create manual node: %d %d %s", status, code, msg)
	}
	node, _ := data["node"].(map[string]any)
	nodeID := uint64(node["id"].(float64))
	nodePath := "/api/v1/relay/nodes/" + itoa(nodeID)

	status, code, _, listData := relayPerform(t, env.h, http.MethodGet, base, "")
	if status != 200 || code != 0 || listData["cert_issuance_enabled"] != false {
		t.Fatalf("list enabled flag = %v (status=%d code=%d)", listData["cert_issuance_enabled"], status, code)
	}

	if _, code, msg, _ := relayPerform(t, env.h, http.MethodGet, nodePath+"/certificate", ""); code == 0 || !strings.Contains(msg, "disabled") {
		t.Fatalf("GET certificate while disabled: code=%d msg=%q", code, msg)
	}
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, nodePath+"/certificate/issue", ""); code == 0 || !strings.Contains(msg, "disabled") {
		t.Fatalf("POST issue while disabled: code=%d msg=%q", code, msg)
	}
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, nodePath+"/certificate/revoke", ""); code == 0 || !strings.Contains(msg, "disabled") {
		t.Fatalf("POST revoke while disabled: code=%d msg=%q", code, msg)
	}
	cpBody := `{"agent_id":` + itoa(env.agent2.ID) + `,"name":"控制面节点","node_id":"/dc1/cp","tls":{"cert_source":"control_plane"}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, cpBody); code == 0 || !strings.Contains(msg, "disabled") {
		t.Fatalf("create control_plane node while disabled: code=%d msg=%q", code, msg)
	}
	_, code, msg, applyData := relayPerform(t, env.h, http.MethodPost, nodePath+"/apply", "")
	if code != 0 {
		t.Fatalf("manual apply: code=%d msg=%s", code, msg)
	}
	task, _ := applyData["task"].(map[string]any)
	payload, _ := task["payload"].(map[string]any)
	if _, exists := payload["certificate_id"]; exists {
		t.Fatalf("manual apply payload unexpectedly has certificate_id: %+v", payload)
	}
}

func TestRelayCertificateIssueDeliverRenewRevokeAndAudit(t *testing.T) {
	caCertFile, caKeyFile, _ := writeRelayTestCA(t)
	env := newRelayEnvWithConfig(t, func(cfg *conf.Config) {
		cfg.Agent.MTLSCAFile = caCertFile
		cfg.Agent.MTLSCAKeyFile = caKeyFile
		cfg.Agent.MTLSCertTTLHours = 24
		cfg.Relay.CertIssuanceEnabled = true
		cfg.Relay.CertTTLHours = 1
	})
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"

	parentBody := `{"agent_id":` + itoa(env.agent2.ID) + `,"name":"中继B","node_id":"/dc1/relay-b","enabled":true,"listen":"0.0.0.0:9443",` +
		`"expose":[{"name":"http","addr":"127.0.0.1:18081","allow_from":["/dc1"]}],` +
		`"tls":{"cert_source":"control_plane","verify_identity":true}}`
	status, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, parentBody)
	if status != 200 || code != 0 {
		t.Fatalf("create parent: %d %d %s", status, code, msg)
	}
	parent := data["node"].(map[string]any)
	parentID := uint64(parent["id"].(float64))
	parentPath := "/api/v1/relay/nodes/" + itoa(parentID)

	childBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"子节点","node_id":"/dc1/relay-b/c","links":[{"peer_id":"/dc1/relay-b","addr":"relay-b.example:9443","dial":"self"}]}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, childBody); code != 0 {
		t.Fatalf("create child: code=%d msg=%s", code, msg)
	}

	status, code, msg, issuedData := relayPerform(t, env.h, http.MethodPost, parentPath+"/certificate/issue", "")
	if status != 200 || code != 0 {
		t.Fatalf("issue cert: %d %d %s", status, code, msg)
	}
	certInfo := issuedData["certificate"].(map[string]any)
	if certInfo["active"] != true || certInfo["issuance_enabled"] != true || certInfo["cert_source"] != "control_plane" {
		t.Fatalf("certificate status unexpected: %+v", certInfo)
	}
	firstSerial, _ := certInfo["serial"].(string)
	fingerprint, _ := certInfo["fingerprint"].(string)
	if firstSerial == "" || len(fingerprint) != 64 {
		t.Fatalf("serial/fingerprint malformed: %q / %q", firstSerial, fingerprint)
	}
	task := issuedData["task"].(map[string]any)
	payload := task["payload"].(map[string]any)
	certIDFloat, ok := payload["certificate_id"].(float64)
	if !ok || certIDFloat <= 0 {
		t.Fatalf("task payload missing certificate_id: %+v", payload)
	}
	certID := uint64(certIDFloat)
	rawTask, _ := json.Marshal(task)
	if strings.Contains(string(rawTask), "PRIVATE KEY") || strings.Contains(string(rawTask), "key_pem") || strings.Contains(string(rawTask), "cert_pem") {
		t.Fatalf("task payload leaked certificate/key material: %s", rawTask)
	}
	rawIssueResp, _ := json.Marshal(issuedData)
	if strings.Contains(string(rawIssueResp), "PRIVATE KEY") || strings.Contains(string(rawIssueResp), "key_pem") {
		t.Fatalf("issue response leaked private key: %s", rawIssueResp)
	}

	bundlePath := "/api/v1/agents/" + itoa(env.agent2.ID) + "/relay-certificates/" + itoa(certID)
	_, code, msg, bundleData := relayPerform(t, env.h, http.MethodGet, bundlePath, "")
	if code != 0 {
		t.Fatalf("get bundle: code=%d msg=%s", code, msg)
	}
	rawBundle, _ := json.Marshal(bundleData)
	if !strings.Contains(string(rawBundle), "PRIVATE KEY") {
		t.Fatalf("agent bundle missing private key: %s", rawBundle)
	}
	cert, _ := parseBundleCertificate(t, bundleData)
	if cert.Subject.CommonName != "relay:/dc1/relay-b" {
		t.Fatalf("CN = %q", cert.Subject.CommonName)
	}
	if len(cert.URIs) != 1 || cert.URIs[0].Scheme != "relay" || cert.URIs[0].Path != "/dc1/relay-b" {
		t.Fatalf("URI SAN unexpected: %+v", cert.URIs)
	}
	hasDNS := false
	for _, dns := range cert.DNSNames {
		if dns == "relay-b.example" || dns == "relay-node-2" {
			hasDNS = true
		}
	}
	hasIP := false
	for _, ip := range cert.IPAddresses {
		if ip.Equal(net.ParseIP("10.0.0.22")) {
			hasIP = true
		}
	}
	if !hasDNS || !hasIP {
		t.Fatalf("SAN missing expected hostnames/IP: dns=%v ip=%v", cert.DNSNames, cert.IPAddresses)
	}
	hasServer, hasClient := false, false
	for _, usage := range cert.ExtKeyUsage {
		if usage == x509.ExtKeyUsageServerAuth {
			hasServer = true
		}
		if usage == x509.ExtKeyUsageClientAuth {
			hasClient = true
		}
	}
	if !hasServer || !hasClient {
		t.Fatalf("EKU missing server/client auth: %+v", cert.ExtKeyUsage)
	}

	_, code, msg, _ = relayPerform(t, env.h, http.MethodGet, "/api/v1/agents/"+itoa(env.agent.ID)+"/relay-certificates/"+itoa(certID), "")
	if code == 0 || !strings.Contains(strings.ToLower(msg), "belong") {
		t.Fatalf("foreign agent bundle access: code=%d msg=%q", code, msg)
	}

	_, code, msg, renewData := relayPerform(t, env.h, http.MethodPost, parentPath+"/certificate/renew", "")
	if code != 0 {
		t.Fatalf("renew: code=%d msg=%s", code, msg)
	}
	renewed := renewData["certificate"].(map[string]any)
	secondSerial, _ := renewed["serial"].(string)
	if secondSerial == "" || secondSerial == firstSerial {
		t.Fatalf("renew serial = %q, want new != %q", secondSerial, firstSerial)
	}
	if !crlHasSerial(t, firstSerial) {
		t.Fatalf("old serial %s not present in CRL after renewal", firstSerial)
	}
	if crlHasSerial(t, secondSerial) {
		t.Fatalf("new active serial %s unexpectedly revoked", secondSerial)
	}

	_, code, msg, revokeData := relayPerform(t, env.h, http.MethodPost, parentPath+"/certificate/revoke", "")
	if code != 0 {
		t.Fatalf("revoke: code=%d msg=%s", code, msg)
	}
	revoked := revokeData["certificate"].(map[string]any)
	if revoked["revoked"] != true || revoked["active"] != false {
		t.Fatalf("revoked status unexpected: %+v", revoked)
	}
	if !crlHasSerial(t, secondSerial) {
		t.Fatalf("revoked serial %s missing from CRL", secondSerial)
	}
	newCertID := uint64(0)
	if taskObj, ok := renewData["task"].(map[string]any); ok {
		if p, ok := taskObj["payload"].(map[string]any); ok {
			if idf, ok := p["certificate_id"].(float64); ok {
				newCertID = uint64(idf)
			}
		}
	}
	if newCertID == 0 {
		t.Fatalf("renew task missing certificate_id")
	}
	_, code, msg, _ = relayPerform(t, env.h, http.MethodGet, "/api/v1/agents/"+itoa(env.agent2.ID)+"/relay-certificates/"+itoa(newCertID), "")
	if code == 0 || !strings.Contains(strings.ToLower(msg), "revoked") {
		t.Fatalf("fetch revoked bundle: code=%d msg=%q", code, msg)
	}

	logs, total, err := S().Audit.List(context.Background(), env.admin, auditsvc.Filter{
		Path: "/api/v1/relay/nodes/certificate/", Page: 1, PageSize: 50,
	})
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	if total < 3 {
		t.Fatalf("audit total = %d, want >= 3 (issue/renew/revoke)", total)
	}
	seen := map[string]bool{}
	wantSemantic := map[string]string{
		"/api/v1/relay/nodes/certificate/issue":  model.SemanticCertificateIssue,
		"/api/v1/relay/nodes/certificate/renew":  model.SemanticCertificateRenew,
		"/api/v1/relay/nodes/certificate/revoke": model.SemanticCertificateRevoke,
	}
	for _, row := range logs {
		seen[row.Path] = true
		want, ok := wantSemantic[row.Path]
		if !ok || row.SemanticAction != want {
			t.Fatalf("audit semantic action = %q on %s, want %q", row.SemanticAction, row.Path, want)
		}
	}
	for _, want := range []string{
		"/api/v1/relay/nodes/certificate/issue",
		"/api/v1/relay/nodes/certificate/renew",
		"/api/v1/relay/nodes/certificate/revoke",
	} {
		if !seen[want] {
			t.Fatalf("audit missing path %s (seen=%v)", want, seen)
		}
	}
}

func TestRelayCertificateApplyReuseAutoRenewAndNodeIDChange(t *testing.T) {
	caCertFile, caKeyFile, _ := writeRelayTestCA(t)
	env := newRelayEnvWithConfig(t, func(cfg *conf.Config) {
		cfg.Agent.MTLSCAFile = caCertFile
		cfg.Agent.MTLSCAKeyFile = caKeyFile
		cfg.Relay.CertIssuanceEnabled = true
		cfg.Relay.CertTTLHours = 1
	})
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"
	body := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"自动签发","node_id":"/dc2/a","enabled":true,` +
		`"links":[{"peer_id":"/dc2","addr":"10.0.0.21:9443","dial":"self"}],` +
		`"tls":{"cert_source":"control_plane"}}`
	_, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, body)
	if code != 0 {
		t.Fatalf("create: code=%d msg=%s", code, msg)
	}
	nodeID := uint64(data["node"].(map[string]any)["id"].(float64))
	nodePath := "/api/v1/relay/nodes/" + itoa(nodeID)

	_, code, msg, apply1 := relayPerform(t, env.h, http.MethodPost, nodePath+"/apply", "")
	if code != 0 {
		t.Fatalf("apply1: code=%d msg=%s", code, msg)
	}
	payload1 := apply1["task"].(map[string]any)["payload"].(map[string]any)
	certID1 := uint64(payload1["certificate_id"].(float64))
	if certID1 == 0 {
		t.Fatalf("apply1 payload missing certificate_id")
	}
	_, code, msg, apply2 := relayPerform(t, env.h, http.MethodPost, nodePath+"/apply", "")
	if code != 0 {
		t.Fatalf("apply2: code=%d msg=%s", code, msg)
	}
	payload2 := apply2["task"].(map[string]any)["payload"].(map[string]any)
	if uint64(payload2["certificate_id"].(float64)) != certID1 {
		t.Fatalf("apply2 rotated certificate unexpectedly: %v -> %v", certID1, payload2["certificate_id"])
	}

	firstCert, err := dao.NewRelayCertificateRepository().GetByID(context.Background(), certID1)
	if err != nil {
		t.Fatalf("load cert: %v", err)
	}
	dueAt := time.Now().UTC().Add(time.Minute)
	if err := db.GetDB().Model(&model.RelayCertificate{}).Where("id = ?", certID1).Update("not_after", dueAt).Error; err != nil {
		t.Fatalf("update not_after: %v", err)
	}
	renewedCount, err := S().Relay.RenewDueCertificates(context.Background())
	if err != nil {
		t.Fatalf("RenewDueCertificates: %v", err)
	}
	if renewedCount != 1 {
		t.Fatalf("renewedCount = %d, want 1", renewedCount)
	}
	active, err := dao.NewRelayCertificateRepository().GetActiveByRelayNode(context.Background(), nodeID, time.Now().UTC())
	if err != nil {
		t.Fatalf("load active cert after auto renew: %v", err)
	}
	if active.SerialNumber == firstCert.SerialNumber || active.ID == firstCert.ID {
		t.Fatalf("auto renew did not rotate cert: %+v", active)
	}

	updateBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"自动签发","node_id":"/dc2/a2","enabled":true,` +
		`"links":[{"peer_id":"/dc2","addr":"10.0.0.21:9443","dial":"self"}],` +
		`"tls":{"cert_source":"control_plane"}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, updateBody); code != 0 {
		t.Fatalf("update node_id: code=%d msg=%s", code, msg)
	}
	if !crlHasSerial(t, active.SerialNumber) {
		t.Fatalf("old serial %s missing from CRL after node_id change", active.SerialNumber)
	}
	_, code, msg, apply3 := relayPerform(t, env.h, http.MethodPost, nodePath+"/apply", "")
	if code != 0 {
		t.Fatalf("apply after node_id change: code=%d msg=%s", code, msg)
	}
	payload3 := apply3["task"].(map[string]any)["payload"].(map[string]any)
	certID3 := uint64(payload3["certificate_id"].(float64))
	if certID3 == 0 || certID3 == active.ID {
		t.Fatalf("apply after node_id change did not issue new cert: id=%d", certID3)
	}
	_, code, msg, bundle3 := relayPerform(t, env.h, http.MethodGet, "/api/v1/agents/"+itoa(env.agent.ID)+"/relay-certificates/"+itoa(certID3), "")
	if code != 0 {
		t.Fatalf("fetch new bundle: code=%d msg=%s", code, msg)
	}
	cert3, _ := parseBundleCertificate(t, bundle3)
	if cert3.Subject.CommonName != "relay:/dc2/a2" {
		t.Fatalf("new cert CN = %q, want relay:/dc2/a2", cert3.Subject.CommonName)
	}
	if len(cert3.URIs) != 1 || cert3.URIs[0].Path != "/dc2/a2" {
		t.Fatalf("new cert URI SAN = %+v", cert3.URIs)
	}
	_, code, msg, statusData := relayPerform(t, env.h, http.MethodGet, nodePath+"/certificate", "")
	if code != 0 {
		t.Fatalf("status after reissue: code=%d msg=%s", code, msg)
	}
	st := statusData["certificate"].(map[string]any)
	if st["active"] != true || st["node_id"] != "/dc2/a2" {
		t.Fatalf("status after reissue = %+v", st)
	}
	if _, ok := st["renew_before"]; !ok {
		t.Fatalf("status missing renew_before: %+v", st)
	}
}

func TestRelayCertificateManualVerifyIdentityValidation(t *testing.T) {
	caCertFile, caKeyFile, _ := writeRelayTestCA(t)
	env := newRelayEnvWithConfig(t, func(cfg *conf.Config) {
		cfg.Agent.MTLSCAFile = caCertFile
		cfg.Agent.MTLSCAKeyFile = caKeyFile
		cfg.Relay.CertIssuanceEnabled = true
	})
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"

	bad := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"x","node_id":"/dc3/a","tls":{"cert_source":"manual","verify_identity":true}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, bad); code == 0 || !strings.Contains(msg, "verify_identity") {
		t.Fatalf("verify_identity without TLS accepted: code=%d msg=%q", code, msg)
	}
	okBody := fmt.Sprintf(`{"agent_id":%d,"name":"手工TLS","node_id":"/dc3/a","tls":{"cert_source":"manual","verify_identity":true,"ca_file":"/etc/relay/ca.crt","cert_file":"/etc/relay/a.crt","key_file":"/etc/relay/a.key"}}`, env.agent.ID)
	_, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, okBody)
	if code != 0 {
		t.Fatalf("manual TLS verify_identity node: code=%d msg=%s", code, msg)
	}
	nodeID := uint64(data["node"].(map[string]any)["id"].(float64))
	_, code, msg, yamlData := relayPerform(t, env.h, http.MethodGet, "/api/v1/relay/nodes/"+itoa(nodeID)+"/yaml", "")
	if code != 0 {
		t.Fatalf("yaml: code=%d msg=%s", code, msg)
	}
	yamlText, _ := yamlData["yaml"].(string)
	if !strings.Contains(yamlText, "verify_identity: true") || !strings.Contains(yamlText, "cert_source: manual") {
		t.Fatalf("yaml missing manual TLS fields: %s", yamlText)
	}
	if strings.Contains(yamlText, "certificate_id") {
		t.Fatalf("yaml preview must not contain certificate_id")
	}
	_, code, msg, _ = relayPerform(t, env.h, http.MethodPost, "/api/v1/relay/nodes/"+itoa(nodeID)+"/certificate/issue", "")
	if code == 0 || !strings.Contains(msg, "manual") {
		t.Fatalf("issue on manual node: code=%d msg=%q", code, msg)
	}
}
