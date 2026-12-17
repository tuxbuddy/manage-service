package middleware

import (
	"net/http"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRelayCertificateSemanticRoutes(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/api/v1/relay/nodes/:id/certificate/issue", model.SemanticCertificateIssue},
		{"/api/v1/relay/nodes/:id/certificate/renew", model.SemanticCertificateRenew},
		{"/api/v1/relay/nodes/:id/certificate/revoke", model.SemanticCertificateRevoke},
	}
	for _, tc := range cases {
		got, resourceType, resourceParam := semanticActionFor(http.MethodPost, tc.path)
		if got != tc.want || resourceType != "relay_certificate" || resourceParam != "id" {
			t.Errorf("semanticActionFor(POST %s) = (%q, %q, %q), want (%q, relay_certificate, id)",
				tc.path, got, resourceType, resourceParam, tc.want)
		}
	}
	aclCases := []struct {
		method, path, want, resourceType, resourceParam string
	}{
		{http.MethodPost, "/api/v1/projects/:project_id/relay/acl", model.SemanticRelayACLCreate, "relay_acl_rule", ""},
		{http.MethodPut, "/api/v1/relay/acl/:id", model.SemanticRelayACLUpdate, "relay_acl_rule", "id"},
		{http.MethodDelete, "/api/v1/relay/acl/:id", model.SemanticRelayACLDelete, "relay_acl_rule", "id"},
		{http.MethodPut, "/api/v1/projects/:project_id/relay/ingress", model.SemanticRelayIngressUpdate, "relay_ingress", "project_id"},
	}
	for _, tc := range aclCases {
		got, resourceType, resourceParam := semanticActionFor(tc.method, tc.path)
		if got != tc.want || resourceType != tc.resourceType || resourceParam != tc.resourceParam {
			t.Errorf("semanticActionFor(%s %s) = (%q, %q, %q), want (%q, %q, %q)",
				tc.method, tc.path, got, resourceType, resourceParam, tc.want, tc.resourceType, tc.resourceParam)
		}
	}
}
