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

func TestEventReceiptScopeAndCursor(t *testing.T) {
	h, token, _ := newDiagnosisAPIEnv(t)
	RegisterAlerts(h)
	dbx := db.GetDB()
	const path = "/api/v1/projects/1/event-delivery-receipts"
	for i := range 15 {
		item := model.EventDelivery{SubscriptionID: 42, ProjectID: 1, EventID: fmt.Sprintf("private-event-%d", i),
			EventType: "agent.offline", Status: model.EventDeliveryPending, Attempts: 2, LastStatus: 503,
			LastError: "receiver-private", Payload: "private-payload", NextAttemptAt: time.Now().UTC()}
		if i == 14 {
			item.ProjectID = 2
		}
		if i == 13 {
			item.Status = model.EventDeliveryDead
		}
		if err := dbx.Create(&item).Error; err != nil {
			t.Fatal(err)
		}
	}
	type receipt struct {
		ID      uint64 `json:"id"`
		Project uint64 `json:"project_id"`
		Status  string `json:"status"`
		HTTP    int    `json:"last_status"`
	}
	request := func(query, auth string, want int) ([]receipt, uint64) {
		t.Helper()
		code, body := diagPerform(h, "GET", path+query, "", ut.Header{Key: "Authorization", Value: "Bearer " + auth})
		if code != want {
			t.Fatalf("query %s status=%d", query, code)
		}
		for _, hidden := range []string{"private", "last_error", "payload", "event_id", "secret", "url"} {
			if strings.Contains(string(body), hidden) {
				t.Fatalf("raw field returned %s", hidden)
			}
		}
		if code != 200 {
			return nil, 0
		}
		var out struct {
			Data struct {
				Items []receipt `json:"items"`
				Next  uint64    `json:"next_before"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.Data.Items == nil {
			t.Fatalf("page response %s", body)
		}
		return out.Data.Items, out.Data.Next
	}
	request("", "", 401)
	request("?status=bogus", token, 400)
	request("?before=0", token, 400)
	request("?before=-1", token, 400)
	a, cursor := request("", token, 200)
	if len(a) != 10 || cursor != a[9].ID || cursor == 0 {
		t.Fatalf("wrong first page %v %d", a, cursor)
	}
	b, end := request(fmt.Sprintf("?before=%d", cursor), token, 200)
	if len(b) != 4 || end != 0 {
		t.Fatal("wrong second page")
	}
	var prev uint64
	for _, x := range append(a, b...) {
		if x.Project != 1 || x.HTTP != 503 || prev != 0 && x.ID >= prev {
			t.Fatal("mixed projects, cursor overlap or missing status")
		}
		prev = x.ID
	}
	dead, _ := request("?status=dead", token, 200)
	if len(dead) != 1 || dead[0].Status != "dead" {
		t.Fatal("dead filter")
	}
	delivered, _ := request("?status=delivered", token, 200)
	if len(delivered) != 0 {
		t.Fatal("empty filter")
	}
}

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
