package parity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestDutyWeekHTTP(t *testing.T) {
	h, token, node := newDiagnosisAPIEnv(t)
	RegisterAlerts(h)
	begin := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	a := model.AlertInstance{ProjectID: 1, AgentID: node, ResourceID: "uuid-diag-api", Source: "metric", Kind: "cpu_usage", State: "resolved",
		FiredAt: begin, Summary: "never-disclose-details", EvidenceJSON: "never-disclose-evidence", EvaluationStatus: "healthy"}
	if err := db.GetDB().Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	transfer := model.IncidentEvent{ProjectID: 1, IncidentID: 17, Action: "handoff", CreatedAt: begin, Note: "never-disclose-note"}
	if err := db.GetDB().Create(&transfer).Error; err != nil {
		t.Fatal(err)
	}
	request := func(user, method, path, data string, want int) map[string]any {
		t.Helper()
		status, b := diagPerform(h, method, "/api/v1/projects/1/duty-weekly"+path, data,
			ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: "Bearer " + user})
		if status != want || strings.Contains(string(b), "never-disclose") {
			t.Fatalf("%s %s status=%d expected=%d", method, path, status, want)
		}
		if want != 200 {
			return nil
		}
		var result struct {
			Code int            `json:"code"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(b, &result); err != nil || result.Code != 0 {
			t.Fatal("weekly API envelope")
		}
		return result.Data
	}
	q := "?start=" + begin.Format(time.DateOnly)
	request("", "GET", q, "", 401)
	request("", "PUT", "/review", "{}", 401)
	for _, bad := range []string{"", "?start=not-a-date", q + "&kind=other", q + "&before=0", q + "&before=-1", q + "&before=18446744073709551615",
		q + "&limit=-1", q + "&limit=0", q + "&limit=999", q + "&limit=xx"} {
		request(token, "GET", bad, "", 400)
	}
	first := request(token, "GET", q, "", 200)
	if first["retention_days"] != float64(0) || first["may_be_incomplete"] != false || first["can_review"] != true || first["kind"] != "signal" || first["summary"].(map[string]any)["signals"] != float64(1) {
		t.Fatal("missing scope")
	}
	stats := first["summary"].(map[string]any)
	if stats["wrong_recovery"].(map[string]any)["fraction"] != nil || stats["evidence"].(map[string]any)["median_seconds"] != nil {
		t.Fatal("no manual review is not zero")
	}
	body := fmt.Sprintf(`{"kind":"signal","id":%d,"occurred_at":%q,"version":0,"outcome":"incorrect","first_evidence_utc":%q}`,
		a.ID, begin.Format(time.RFC3339Nano), begin.Add(7*time.Second).Format(time.RFC3339Nano))
	for _, bad := range []string{"{", "{}", strings.Replace(body, "incorrect", "mixed", 1), strings.Replace(body, `"version":0`, `"version":null`, 1),
		strings.Replace(body, `"version":0`, `"version":-1`, 1), strings.Replace(body, `"first_evidence_utc"`, `"old"`, 1)} {
		request(token, "PUT", "/review", bad, 400)
	}
	if request(token, "PUT", "/review", body, 200)["version"] != float64(1) {
		t.Fatal("receipt")
	}
	request(token, "PUT", "/review", body, 409)
	updated := request(token, "GET", q+"&limit=1&kind=handoff", "", 200)
	v := updated["summary"].(map[string]any)
	if v["wrong_recovery"].(map[string]any)["fraction"] != float64(1) || v["evidence"].(map[string]any)["p90_seconds"] != float64(7) {
		t.Fatal(v)
	}
	row := updated["items"].([]any)[0].(map[string]any)
	if row["outcome"] != "not_checked" || row["kind"] != "handoff" {
		t.Fatal(row)
	}
	hBody := fmt.Sprintf(`{"kind":"handoff","id":%d,"occurred_at":%q,"version":0,"outcome":"independent"}`, transfer.ID, begin.Format(time.RFC3339Nano))
	request(token, "PUT", "/review", hBody, 200)
	request(token, "PUT", "/review", hBody, 409)
	after := request(token, "GET", q, "", 200)
	if after["summary"].(map[string]any)["independent"].(map[string]any)["fraction"] != float64(1) {
		t.Fatal("lost handoff")
	}
	var persisted model.AlertInstance
	if err := db.GetDB().First(&persisted, a.ID).Error; err != nil || persisted.State != "resolved" || persisted.EvidenceJSON != a.EvidenceJSON {
		t.Fatal("changed alert")
	}
}

// Even an admin key must never count as a person's review. Exercise the
// production middleware, including the user-shaped service identity.
func TestDutyWeekMachineReadOnly(t *testing.T) {
	h, token := newServiceAccountEnv(t)
	services.Init()
	RegisterAlerts(h)
	p := model.Project{Name: "week-scope", OwnerID: 1}
	if err := db.GetDB().Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	event := model.IncidentEvent{ProjectID: p.ID, IncidentID: 1, Action: "handoff", CreatedAt: at}
	if err := db.GetDB().Create(&event).Error; err != nil {
		t.Fatal(err)
	}
	status, created := saRequest(t, h, "POST", "/api/v1/service-accounts", token, "", `{"name":"report","scopes":["admin"]}`)
	key, _ := created["key"].(string)
	if status != 200 || key == "" {
		t.Fatal("create reporting account", status)
	}
	path := fmt.Sprintf("/api/v1/projects/%d/duty-weekly", p.ID)
	status, view := saRequest(t, h, "GET", path+"?start="+at.Format(time.DateOnly), "", key, "")
	if status != 200 || view["can_review"] != false {
		t.Fatal("expected read-only view", status)
	}
	body := fmt.Sprintf(`{"kind":"handoff","id":%d,"occurred_at":%q,"version":0,"outcome":"independent"}`, event.ID, at.Format(time.RFC3339Nano))
	if status, _ := saRequest(t, h, "PUT", path+"/review", "", key, body); status != 403 {
		t.Fatal("accepted machine vote", status)
	}
	if status, _ := saRequest(t, h, "PUT", path+"/review", token, "", body); status != 200 {
		t.Fatal("person could not write first vote", status)
	}
}
