package ops

import (
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestNormalizeTargetReportStatus 锁定 agent 回执的状态归一契约（manage-agent#29）：
// denied 必须落 failed 并保留原因，未知取值仍要拒绝（不静默吞掉协议漂移）。
func TestNormalizeTargetReportStatus(t *testing.T) {
	cases := []struct {
		name       string
		status     string
		message    string
		wantStatus string
		wantMsg    string
	}{
		{"成功原样", "success", "", model.OpsTargetSuccess, ""},
		{"大写归一", " FAILED ", "boom", model.OpsTargetFailed, "boom"},
		{"命令超时保留", "timeout", "", model.OpsTargetTimeout, ""},
		{
			name:       "拒绝执行落失败并保留原因",
			status:     model.OpsTargetDenied,
			message:    "DENIED_BY_LOCAL_POLICY: upgrade is disabled by control_plane.allow_upgrade",
			wantStatus: model.OpsTargetFailed,
			wantMsg:    "DENIED_BY_LOCAL_POLICY: upgrade is disabled by control_plane.allow_upgrade",
		},
		{
			name:       "拒绝执行无原因走兜底",
			status:     "DENIED",
			wantStatus: model.OpsTargetFailed,
			wantMsg:    deniedByLocalPolicyMessage,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotStatus, gotMsg, err := normalizeTargetReportStatus(c.status, c.message)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotStatus != c.wantStatus || gotMsg != c.wantMsg {
				t.Fatalf("got (%s, %q), want (%s, %q)", gotStatus, gotMsg, c.wantStatus, c.wantMsg)
			}
		})
	}
	if _, _, err := normalizeTargetReportStatus("bogus", ""); err == nil {
		t.Fatal("unknown status must be rejected")
	}
}
