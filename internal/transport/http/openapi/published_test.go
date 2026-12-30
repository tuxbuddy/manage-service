package openapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestPublishedOpenAPI checks the actual file consumed by the SDK release
// and the embedded HTTP endpoint, independently of the generator.
func TestPublishedOpenAPI(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), SpecFile))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for path, item := range spec.Paths {
		for key := range item {
			switch key {
			case "get", "put", "post", "delete", "options", "head", "patch", "trace",
				"summary", "description", "servers", "parameters", "$ref":
			default:
				if !strings.HasPrefix(key, "x-") {
					t.Errorf("invalid OpenAPI 3.0 path item field %q on %s", key, path)
				}
			}
		}
	}

	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	// Walk the serialized document once, without following potentially cyclic refs.
	missing := map[string]int{}
	var visit func(any)
	visit = func(value any) {
		switch node := value.(type) {
		case map[string]any:
			if ref, exists := node["$ref"]; exists {
				s, _ := ref.(string)
				name, local := strings.CutPrefix(s, "#/components/schemas/")
				if !local || spec.Components.Schemas[name] == nil {
					missing[s]++
				}
			}
			for _, v := range node {
				visit(v)
			}
		case []any:
			for _, v := range node {
				visit(v)
			}
		}
	}
	visit(doc)
	for ref, count := range missing {
		t.Errorf("%d unresolved schema references to %q", count, ref)
	}

	for _, key := range []string{"internal.app.agent.RuntimeStatus", "internal.app.agent.View"} {
		var status struct {
			Properties map[string]struct {
				Type  string          `json:"type"`
				Items json.RawMessage `json:"items"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(spec.Components.Schemas[key], &status); err != nil {
			t.Fatalf("missing %s: %v", key, err)
		}
		stats := status.Properties["persistence_stats"]
		if stats.Type != "array" || len(stats.Items) == 0 || status.Properties["edge"].Type != "object" || status.Properties["project_id"].Type != "integer" {
			t.Errorf("%s must expose the owning project and the original JSON shapes", key)
		}
	}
	var envelope struct {
		Type       string   `json:"type"`
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(spec.Components.Schemas["Error"], &envelope); err != nil {
		t.Fatalf("invalid Error schema: %v", err)
	}
	_, hasData := envelope.Properties["data"]
	slices.Sort(envelope.Required)
	if !hasData || envelope.Type != "object" || !slices.Equal(envelope.Required, []string{"code", "message"}) ||
		envelope.Properties["code"].Type != "integer" || envelope.Properties["message"].Type != "string" ||
		envelope.Properties["trace_id"].Type != "string" {
		t.Error("Error must match the HTTP error envelope; data and trace_id are optional")
	}
}

// Guard the client-visible shape independently of any Go type names. A list of
// bare incidents would leave the queue without a link back to its source.
func TestDutyQueuePublishedContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), SpecFile))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	get := func(at map[string]any, keys ...string) map[string]any {
		t.Helper()
		for _, k := range keys {
			next, ok := at[k].(map[string]any)
			if !ok {
				t.Fatalf("missing published object %q in %v", k, keys)
			}
			at = next
		}
		return at
	}
	properties := func(obj map[string]any) map[string]any {
		t.Helper()
		if ref, ok := obj["$ref"].(string); ok {
			obj = get(doc, "components", "schemas", strings.TrimPrefix(ref, "#/components/schemas/"))
		}
		return get(obj, "properties")
	}
	const project = "/api/v1/projects/{project_id}/"
	const alert = "/api/v1/alerts/{alert_id}/"
	dataFor := func(path, method string) map[string]any {
		t.Helper()
		return properties(get(doc, "paths", path, method, "responses", "200", "content", "application/json", "schema", "properties", "data"))
	}
	bodyFor := func(path, method string) map[string]any {
		t.Helper()
		return properties(get(doc, "paths", path, method, "requestBody", "content", "application/json", "schema"))
	}
	memberFields := func(at map[string]any, keys ...string) {
		t.Helper()
		for _, key := range keys {
			get(at, key)
		}
	}
	const quick = "/api/v1/instances/quick-search"
	search := dataFor(quick, "get")
	memberFields(search, "list", "match", "ambiguous", "exact_ip")
	// Ordinary search keeps the original view. A unique IP lookup returns
	// only identity fields, with no other matches on ambiguity.
	memberFields(properties(get(search, "list", "items")), "id", "ip", "hostname", "project_id", "agent_uuid")
	target := properties(get(search, "match"))
	memberFields(target, "id", "project_id", "ip", "hostname")
	if len(target) != 4 || get(search, "ambiguous")["type"] != "boolean" || get(search, "exact_ip")["type"] != "boolean" {
		t.Fatal("unexpected exact IP contract")
	}
	for path, params := range map[string][]string{
		quick:                               {"keyword", "exact_ip"},
		project + "incidents":               {"status", "page", "page_size"},
		project + "incidents/{incident_id}": {"alert_id", "before"},
		project + "alert-deliveries":        {"incident_id", "alert_id", "before"},
		alert + "investigation":             {"window"},
		alert + "verifications":             {"page", "page_size"},
		project + "verification-tasks/{task_id}/sample-comparison": {"attempt_id", "evidence_id"},
		project + "verification-tasks":                             {"status", "page", "page_size"},
		project + "bpf/histograms":                                 {"agent_id", "kind", "resource_id", "from", "to", "label", "limit"},
	} {
		op := get(doc, "paths", path, "get")
		keys := map[string]bool{}
		for _, raw := range op["parameters"].([]any) {
			p := raw.(map[string]any)
			if p["in"] == "query" {
				if strings.HasSuffix(path, "/sample-comparison") && p["required"] != true {
					t.Fatalf("sample comparison requires %v", p["name"])
				}
				keys[p["name"].(string)] = true
			}
		}
		for _, key := range params {
			if !keys[key] {
				t.Errorf("%s is missing query parameter %s", path, key)
			}
		}
	}
	policy := bodyFor(project+"alert-duty", "put")
	memberFields(policy, "version", "default_group", "escalation_group", "claim_timeout_sec", "external_only")
	silence := bodyFor(project+"alert-silences", "post")
	memberFields(silence, "starts_at", "ends_at", "reason", "group_name", "agent_id")
	for _, body := range []map[string]any{policy, silence} {
		for _, key := range []string{"id", "project_id", "created_by_id", "updated_by_id", "canceled_at", "canceled_by_id"} {
			if _, exists := body[key]; exists {
				t.Errorf("server-assigned field %s in request", key)
			}
		}
	}
	memberFields(bodyFor(project+"incidents/{incident_id}/actions", "post"), "version", "action", "related_version", "next_step")
	memberFields(dataFor(project+"alert-duty", "get"), "groups", "active_channels", "policy", "silences")
	memberFields(dataFor(project+"incidents/{incident_id}", "get"), "can_manage", "alerts", "events", "incident", "candidates")
	memberFields(dataFor(alert+"incident", "post"), "version", "status", "group_name", "owner_id")
	memberFields(dataFor(alert+"investigation", "get"), "series", "comparisons", "judgment", "impact", "next_step")
	week := dataFor(project+"duty-weekly", "get")
	memberFields(week, "project_id", "week_start", "end_exclusive", "calculated_at", "can_review", "kind", "summary", "items", "next_before", "retention_days", "may_be_incomplete")
	memberFields(properties(get(week, "items", "items")), "kind", "id", "version", "outcome", "occurred_at", "observation", "attempts", "first_evidence_utc")
	summary := properties(get(week, "summary"))
	memberFields(summary, "signals", "observation", "recovery", "attempts", "without_attempt", "handoffs", "resolved", "reviewed")
	for _, key := range []string{"wrong_recovery", "conclusive", "independent"} {
		prop := properties(get(summary, key))
		memberFields(prop, "count", "denominator", "fraction")
		if get(prop, "fraction")["nullable"] != true {
			t.Fatalf("%s must distinguish no denominator from zero", key)
		}
	}
	timing := properties(get(summary, "evidence"))
	memberFields(timing, "valid", "missing", "median_seconds", "p90_seconds")
	for _, key := range []string{"median_seconds", "p90_seconds"} {
		if get(timing, key)["nullable"] != true {
			t.Errorf("empty timing %s", key)
		}
	}
	memberFields(bodyFor(project+"duty-weekly/review", "put"), "kind", "id", "version", "outcome", "occurred_at", "first_evidence_utc")
	memberFields(dataFor(project+"duty-weekly/review", "put"), "kind", "id", "version")
	q, ok := get(doc, "paths", project+"duty-weekly", "get")["parameters"].([]any)
	if !ok {
		t.Fatal("weekly query")
	}
	foundStart := false
	for _, input := range q {
		p, _ := input.(map[string]any)
		if p["name"] == "start" && p["in"] == "query" && p["required"] == true {
			foundStart = true
		}
	}
	if !foundStart {
		t.Error("start date should be required")
	}
	status := dataFor(project+"telemetry-status", "get")
	memberFields(status, "store", "export", "host_replay", "agent_traffic", "sqlite_writes", "ingest", "heartbeat_storage", "incomplete_writes")
	memberFields(properties(get(status, "plugin_uploads")), "stored_batches_total", "unmarked_batches_total", "replayed_batches_total", "deduplicated_rows_total", "conflicts_total", "evictions_total", "projection_failures_total", "external_unconfirmed_total", "external_reconciled_total", "external_unavailable_total", "receipt_limit", "receipt_seconds")
	upload := get(doc, "paths", "/api/v1/agents/{agent_id}/plugin-data", "post")
	params, _ := upload["parameters"].([]any)
	matches := 0
	for _, item := range params {
		p, _ := item.(map[string]any)
		if p["name"] == "X-Manage-Plugin-Upload" && p["in"] == "header" && p["required"] == false && get(p, "schema")["pattern"] == "^[0-9a-f]{32}$" {
			matches++
		}
	}
	if matches != 1 || get(upload, "requestBody", "content", "application/octet-stream", "schema")["format"] != "binary" {
		t.Fatal("plugin delivery request")
	}
	memberFields(get(upload, "responses"), "200", "400", "409", "500", "503")
	memberFields(dataFor("/api/v1/agents/{agent_id}/plugin-data", "post"), "ok", "rows")
	memberFields(properties(get(status, "incomplete_writes")), "total", "metric_batches_total", "plugin_batches_total",
		"receipts_total", "histograms_total", "kernel_events_total", "last_detected_at")
	storage := properties(get(status, "heartbeat_storage"))
	memberFields(storage, "completed_total", "written_total", "direct_total", "reused_total", "superseded_total",
		"equivalent_total", "rejected_total", "unconfirmed_total", "last_unconfirmed_at")
	traffic := properties(get(status, "agent_traffic"))
	for _, class := range []string{"upload", "heartbeat", "task_pull"} {
		lane := properties(get(traffic, class))
		memberFields(lane, "queued_total", "resumed_total", "canceled_total", "full_total", "timeouts_total")
		memberFields(properties(get(lane, "timing")), "wait_finished_total", "wait_ge_500ms_total", "wait_max_ms",
			"handler_finished_total", "handler_ge_500ms_total", "handler_max_ms", "deadline_after_acquire_total")
	}
	memberFields(properties(get(status, "host_replay")), "receipt_limit", "receipt_hours", "archive_buckets", "archive_per_bucket", "archive_hits_total", "archive_evictions_total")
	memberFields(properties(get(status, "histogram_writes")), "accepted_total", "failed_total", "duplicate_total", "last_failure", "rollups_enabled")
	distribution := properties(get(dataFor(project+"bpf/histograms", "get"), "list", "items"))
	memberFields(distribution, "buckets", "granularity", "sample_count", "total_count", "truncated", "incomplete_samples", "legacy_rollup")
	delivery := properties(get(dataFor(project+"alert-deliveries", "get"), "items", "items"))
	memberFields(delivery, "status", "reason", "alert_id", "incident_id", "attempts")
	for _, field := range []string{"url", "config", "payload", "response", "token", "secret"} {
		if _, present := delivery[field]; present {
			t.Errorf("delivery contract exposes %s", field)
		}
	}
	entry := properties(get(doc, "paths", "/api/v1/projects/{project_id}/incidents",
		"get", "responses", "200", "content", "application/json", "schema",
		"properties", "data", "properties", "list", "items"))
	for _, field := range []string{"id", "version", "owner_id", "group_name", "status"} {
		get(entry, field)
	}
	preview := properties(get(entry, "preview"))
	for _, field := range []string{"alert_id", "target_label", "target_value", "fired_at", "active_count", "alert_count", "more"} {
		get(preview, field)
	}
	peer := properties(get(preview, "peers", "items"))
	for _, field := range []string{"incident_id", "alert_id", "target_label", "target_value"} {
		get(peer, field)
	}
}
