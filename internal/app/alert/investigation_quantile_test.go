package alert

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestInvestigationLimitsReportedLatencyToItsSegment(t *testing.T) {
	for kind, pct := range map[string]string{
		"db_write_p99_ms": "P99", "db_remote_ack_p99_ms": "P99", "db_lock_wait_p99_ms": "P99",
		"sched.runqlat_p99_ms": "P99", "container_checkout_p95_ms": "P95",
	} {
		for _, state := range []string{"firing", "closed", "resolved"} {
			alert := &model.AlertInstance{Kind: kind, Source: model.AlertSourceMetric, State: state, EvaluationStatus: evalBreached}
			v := describeInvestigation(alert)
			if !strings.Contains(v.NextStep, "分段 "+pct) || !strings.Contains(v.NextStep, "原始观测") {
				t.Fatalf("missing scope for %s/%s: %q", kind, state, v.NextStep)
			}
			if state == "resolved" && !strings.Contains(v.Judgment, "独立验证") {
				t.Fatalf("missing signal boundary: %s", v.Judgment)
			}
			alert.Source = model.AlertSourceExternal
			if strings.Contains(describeInvestigation(alert).NextStep, "分段") {
				t.Fatal("attributed external signal")
			}
		}
	}
}
