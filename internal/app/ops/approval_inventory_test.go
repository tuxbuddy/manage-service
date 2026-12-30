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
			if !r.Required || r.Key != "diagnosis.net_path" {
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
	if len(rows) != 20 || required != 20 || covered != 1 || separated != 0 {
		t.Fatal("recheck the B06 denominator and implementation evidence")
	}
	t.Logf("assessment only: %d registered operations, %d/%d bound one-time credential, %d/%d mandatory independent reviewer",
		len(actions), covered, required, separated, required)
}
