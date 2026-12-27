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
