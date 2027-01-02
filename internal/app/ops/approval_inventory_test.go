package ops

import (
	"encoding/json"
	"os"
	"testing"
)

// This is an explicit planning denominator, not a decision engine. New
// operations require their own resource, policy and approval evidence.
func TestB06ActionInventory(t *testing.T) {
	raw, err := os.ReadFile("testdata/approval_actions.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Key         string
		Ops         string
		Target      string
		Parameters  string
		Policy      string
		Audit       string
		Required    bool
		Credential  bool
		Independent bool
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	// Exercise the corresponding flows in job/dispatch_test.go, job/job_test.go,
	// patch/execution_test.go and patch/service_test.go. The file step is a
	// distinct operation covered by the mandatory L2+ playbook credential.
	credentialActions := map[string]bool{"diagnosis.net_path": true, "job.execute": true, "job.distribute": true, "patch.apply": true, "patch.reboot": true}
	seen := make(map[string]bool)
	actions := make(map[string]bool)
	required, covered, separated := 0, 0, 0
	for _, r := range rows {
		if r.Key == "" || seen[r.Key] || r.Target == "" || r.Parameters == "" || r.Policy == "" || r.Audit == "" {
			t.Fatalf("incomplete or duplicate assessment: %q", r.Key)
		}
		seen[r.Key] = true
		if r.Ops != "" {
			if !validActions[r.Ops] {
				t.Fatalf("not registered: %q", r.Ops)
			}
			actions[r.Ops] = true
		}
		if r.Required {
			required++
		}
		if r.Credential {
			covered++
			if !r.Required || !credentialActions[r.Key] {
				t.Fatalf("recheck credential evidence for %q", r.Key)
			}
		}
		if r.Independent {
			separated++
		}
	}
	for action, on := range validActions {
		if on && !actions[action] {
			t.Fatalf("unreviewed agent action: %s", action)
		}
	}
	if len(rows) != 24 || required != 24 || covered != len(credentialActions) || separated != 0 {
		t.Fatal("recheck the B06 denominator and implementation evidence")
	}
	t.Logf("assessment only: %d registered operations, %d/%d bound one-time credential, %d/%d mandatory independent reviewer",
		len(actions), covered, required, separated, required)
}
