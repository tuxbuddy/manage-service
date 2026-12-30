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
