package parity

import (
	"fmt"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestExactIPBeforeQuickSearchLimit(t *testing.T) {
	h, token, id := newBPFHandlerEnv(t)
	RegisterInstance(h)
	const endpoint = "/api/v1/instances/quick-search?keyword="
	repo := dao.NewAgentRepository()
	for i := 100; i <= 125; i++ {
		a := &model.Agent{AgentUUID: fmt.Sprintf("near-ip-%d", i), IP: fmt.Sprintf("10.0.0.%d", i), Hostname: "matches-10.0.0.10", ProjectID: 1, Status: model.AgentStatusAllowed}
		if err := repo.Create(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func(suffix string) map[string]any {
		t.Helper()
		status, payload := bpfGet(h, token, endpoint+suffix)
		if status != 200 || payload["code"] != float64(0) {
			t.Fatalf("%v %+v", status, payload)
		}
		return payload["data"].(map[string]any)
	}
	if got := lookup("10.0.0.10"); got["exact_ip"] != nil || len(got["list"].([]any)) != 20 {
		t.Fatalf("changed fuzzy search: %v", got["exact_ip"])
	}
	if got := lookup("10.0.0.10&exact_ip=false"); got["exact_ip"] != nil || got["match"] != nil || len(got["list"].([]any)) != 20 {
		t.Fatal("changed explicit fuzzy search")
	}
	if got := lookup("10.0.0.1&exact_ip=true"); got["exact_ip"] != true || got["match"] != nil || got["list"] != nil || got["ambiguous"] != false {
		t.Fatal("fuzzy result returned as a target")
	}
	got := lookup("10.0.0.10&exact_ip=true")
	row, matched := got["match"].(map[string]any)
	if got["exact_ip"] != true || got["ambiguous"] != false || !matched || got["list"] != nil {
		t.Fatal("expected one visible match")
	}
	if len(row) != 4 || row["id"] != float64(id) || row["project_id"] != float64(1) || row["ip"] != "10.0.0.10" || row["hostname"] != "node-bpf" {
		t.Fatal(row)
	}
	if err := repo.Create(t.Context(), &model.Agent{AgentUUID: "alias-map", IP: "::ffff:a00:a", ProjectID: 1}); err != nil {
		t.Fatal(err)
	}
	got = lookup("10.0.0.10&exact_ip=true")
	if got["ambiguous"] != true || got["match"] != nil || got["list"] != nil {
		t.Fatal("duplicate hidden")
	}
	for _, key := range []string{"&exact_ip=true", "abc&exact_ip=true", "10.0.0.10&exact_ip=maybe", "10.0.0.10&exact_ip=false&exact_ip=true", "10.0.0.10&exact_ip=true&keyword=10.0.0.2"} {
		if status, doc := bpfGet(h, token, endpoint+key); status < 400 && doc["code"] == float64(0) {
			t.Fatalf("invalid filter: %s", key)
		}
	}
	if status, doc := bpfGet(h, "", endpoint+"10.0.0.10&exact_ip=true"); status < 400 && doc["code"] == float64(0) {
		t.Fatal("missing authentication accepted")
	}
}
