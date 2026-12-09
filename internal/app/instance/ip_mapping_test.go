package instance

import (
	"context"
	"testing"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// 资产 IP 映射必须校验 IP 格式，脏值不能落库。
func TestAddIPMappingValidatesIP(t *testing.T) {
	svc, admin, projectID := newClusterTestEnv(t)
	ctx := context.Background()

	agent, err := agentsvc.NewService().CreateManual(ctx, admin, agentsvc.ManualInput{
		ProjectID: projectID, Hostname: "host-1", IP: "10.0.0.1",
	})
	if err != nil {
		t.Fatalf("create manual agent: %v", err)
	}

	if _, err := svc.AddIPMapping(ctx, admin, agent.ID, "999.9.9.9", false); err == nil {
		t.Fatal("invalid ip mapping accepted")
	} else if code := apperrors.GetErrorCode(err); code != apperrors.CodeBadRequest {
		t.Fatalf("invalid ip code = %d, want %d (%v)", code, apperrors.CodeBadRequest, err)
	}
	if _, err := svc.AddIPMapping(ctx, admin, agent.ID, "not-an-ip", false); err == nil {
		t.Fatal("non-ip mapping accepted")
	}

	row, err := svc.AddIPMapping(ctx, admin, agent.ID, "10.0.0.2", true)
	if err != nil {
		t.Fatalf("valid ip mapping rejected: %v", err)
	}
	if row.IP != "10.0.0.2" || !row.IsPrimary {
		t.Fatalf("mapping = %+v, want ip 10.0.0.2 primary", row)
	}
}
