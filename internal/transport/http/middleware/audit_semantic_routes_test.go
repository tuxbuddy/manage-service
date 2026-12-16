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
}
