package parity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestIncidentHTTPAuthorizationAndCAS(t *testing.T) {
	h, token, node := newDiagnosisAPIEnv(t)
	RegisterAlerts(h)
	RegisterVerification(h)
	a := model.AlertInstance{AgentID: node, ProjectID: 1, RuleID: 1, ResourceID: "uuid-diag-api", Source: "metric", Kind: "cpu_usage", State: "firing", Severity: "warning", FiredAt: time.Now().UTC(), EvidenceJSON: `{"source":"trace"}`}
	if err := db.GetDB().Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	request := func(user, method, path, body string, want int) map[string]any {
		t.Helper()
		status, b := diagPerform(h, method, "/api/v1/"+path, body, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: "Bearer " + user})
		if status != want {
			t.Fatalf("%s %s status=%d expected=%d body=%.200s", method, path, status, want, b)
		}
		if want != 200 {
			return nil
		}
		var v struct {
			Code int            `json:"code"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(b, &v); err != nil || v.Code != 0 {
			t.Fatalf("invalid response %s", b)
		}
		return v.Data
	}
	p := "projects/1/"
	alert := fmt.Sprintf("alerts/%d", a.ID)
	paths := []string{p + "alert-duty", p + "telemetry-status", p + "alert-deliveries", p + "incidents", alert + "/investigation", alert + "/verifications"}
	for _, path := range paths {
		request("", "GET", path, "", 401)
		request(token, "GET", path, "", 200)
	}
	if request(token, "GET", p+"incidents", "", 200)["total"] != float64(0) {
		t.Fatal("read created an incident")
	}
	for _, endpoint := range []string{"alert-deliveries?before=-2", "alert-deliveries?alert_id=0", "alert-deliveries?incident_id=x"} {
		request(token, "GET", p+endpoint, "", 400)
	}
	for _, endpoint := range []string{p + "incidents", p + "verification-tasks", alert + "/verifications"} {
		r := request(token, "GET", endpoint+"?page=2&page_size=111", "", 200)
		if r["page"] != float64(2) || r["page_size"] != float64(100) {
			t.Fatalf("page limits %s: %v", endpoint, r)
		}
	}
	for _, req := range [][2]string{
		{"PUT", p + "alert-duty"}, {"POST", p + "alert-silences"}, {"DELETE", p + "alert-silences/1"},
		{"GET", p + "incidents/1"}, {"POST", p + "incidents/1/actions"}, {"POST", alert + "/incident"},
	} {
		request("", req[0], req[1], "{}", 401)
	}
	if hs, ok := request(token, "GET", p+"telemetry-status", "", 200)["histogram_writes"].(map[string]any); !ok || hs["failed_total"] == nil {
		t.Fatal("missing replica histogram status")
	}
	request(token, "GET", p+"incidents?status=bogus", "", 400)
	request(token, "GET", alert+"/investigation?window=bad", "", 400)
	request(token, "POST", alert+"/incident", "{}", 200)
	i := request(token, "POST", alert+"/incident", "{}", 200)
	path := p + "incidents/" + fmt.Sprint(i["id"])
	if i["version"] != float64(1) || i["status"] != "open" {
		t.Fatalf("unexpected result %v", i)
	}
	request(token, "GET", path+"?alert_id=bad", "", 400)
	request(token, "GET", path+"?before=0", "", 400)
	request(token, "POST", path+"/actions", `{"version":1,"action":"claim"}`, 200)
	request(token, "POST", path+"/actions", `{"version":1,"action":"claim"}`, 409)
	request(token, "POST", path+"/actions", `{"version":2,"action":"handoff","impact":"A","next_step":"follow up"}`, 200)
	view := request(token, "GET", alert+"/investigation", "", 200)
	if view["impact"] != "A" || view["next_step"] != "follow up" {
		t.Fatal("stale investigation")
	}
	request(token, "PUT", p+"alert-duty", `{"default_group":"orders","claim_timeout_sec":15,"escalation_group":"backup","project_id":9}`, 200)
	request(token, "PUT", p+"alert-duty", `{"default_group":"stale"}`, 409)
	policy := request(token, "GET", p+"alert-duty", "", 200)["policy"].(map[string]any)
	if policy["project_id"] != float64(1) || policy["default_group"] != "orders" {
		t.Fatalf("policy id injection: %v", policy)
	}
	silence := fmt.Sprintf(`{"starts_at":%q,"ends_at":%q,"reason":"upgrade","project_id":9,"created_by_id":12345,"canceled_at":"2026-01-01T00:00:00Z"}`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
	mute := request(token, "POST", p+"alert-silences", silence, 200)
	if mute["project_id"] != float64(1) || mute["created_by_id"] == float64(12345) || mute["canceled_at"] != nil {
		t.Fatal("silence id injection")
	}
	request(token, "DELETE", p+"alert-silences/"+fmt.Sprint(mute["id"]), "", 200)
	ch := request(token, "POST", "alert-channels", `{"name":"off","type":"webhook","config":{"url":"http://127.0.0.1:1/not-called"},"enabled":false,"project_id":1,"group_name":"orders"}`, 200)["channel"].(map[string]any)
	if ch["enabled"] != false || ch["group_name"] != "orders" || ch["project_id"] != float64(1) {
		t.Fatalf("disabled scope lost: %v", ch)
	}
	v := request(token, "GET", p+"alert-duty", "", 200)
	if v["active_channels"] != float64(0) || strings.Contains(fmt.Sprint(v), "127.0.0.1") {
		t.Fatal("channel leaked")
	}
}
