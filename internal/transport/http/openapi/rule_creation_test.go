package openapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublishedRuleCreationRefusal(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), SpecFile))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Description string
				Headers     map[string]any
				Content     map[string]any
			}
		}
	}
	if err = json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	methods := doc.Paths["/api/v1/projects/{project_id}/alert-rules"]
	codes := methods["post"].Responses
	retry := codes["503"]
	if !strings.Contains(retry.Description, "1012") || retry.Headers["Retry-After"] == nil || retry.Content["application/json"] == nil || codes["500"].Description == "" || codes["500"].Headers["Retry-After"] != nil {
		t.Fatal("need a scoped 503 for a confirmed refusal and a separate ambiguous outcome")
	}
	if strings.Contains(methods["get"].Responses["503"].Description, "1012") {
		t.Fatal("write refusal advertised on read")
	}
}
