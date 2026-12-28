package middleware

import (
	"net/http"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Route-level labels complement the business records. In particular, a generic
// ops.create label alone does not show a package version or an approved target.
func TestB06AuditRoutes(t *testing.T) {
	for _, r := range []struct{ path, action, resource string }{
		{"/api/v1/projects/:project_id/commands/:command_id/run", model.SemanticCommandRun, "command"},
		{"/api/v1/projects/:project_id/ops-tasks", model.SemanticOpsCreate, "ops_task"},
		{"/api/v1/ops-tasks/:task_id/retry", model.SemanticOpsRetry, "ops_task"},
		{"/api/v1/artifacts", model.SemanticArtifactUpload, "artifact"},
		{"/api/v1/projects/:project_id/diagnosis-tasks", model.SemanticDiagnosisCreate, "diagnosis_task"},
		{"/api/v1/projects/:project_id/diagnosis-tasks/approvals", model.SemanticDiagnosisApprove, "approval_credential"},
		{"/api/v1/projects/:project_id/verification-tasks", model.SemanticVerificationCreate, "verification_task"},
		{"/api/v1/projects/:project_id/baselines/scan", model.SemanticBaselineScanTrigger, "baseline_scan"},
	} {
		action, typ, _ := semanticActionFor(http.MethodPost, r.path)
		if action != r.action || typ != r.resource {
			t.Errorf("%s: %q %q", r.path, action, typ)
		}
	}
	for _, path := range []string{
		"/api/v1/agents/:agent_id/vulnerabilities/remediate",
		"/api/v1/diagnosis-tasks/:task_id/reconcile",
		"/api/v1/agents/:agent_id/ops-tasks/:target_id/result",
	} {
		action, typ, _ := semanticActionFor(http.MethodPost, path)
		t.Logf("%s route semantic=%q resource=%q", path, action, typ)
	}
}
