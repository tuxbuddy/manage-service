package legacytrpc

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// useBackend 把 legacy 适配器的回环调用指向测试后端。
func useBackend(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	parsed, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("parse backend url: %v", err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}
	previous := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Server: conf.ServerConfig{Port: port}}
	t.Cleanup(func() { conf.GlobalConfig = previous })
}

func callLegacy(t *testing.T, path, body string, headers ...ut.Header) map[string]any {
	t.Helper()
	h := server.New()
	Register(h)
	rec := ut.PerformRequest(h.Engine, http.MethodPost, path,
		&ut.Body{Body: strings.NewReader(body), Len: len(body)},
		append([]ut.Header{{Key: "Content-Type", Value: "application/json"}}, headers...)...)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %s: %v", rec.Body.String(), err)
	}
	return out
}

func TestRepositoryNodeHeartbeatUsesNodeToken(t *testing.T) {
	useBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repository-node/heartbeat" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("X-Repository-Node-Token"); got != "node-secret" {
			t.Errorf("node token = %q", got)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if numberValue(body["node_id"]) != 9 || stringValue(body["version"]) != "v1.2.3" {
			t.Errorf("body = %s", raw)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})

	out := callLegacy(t, "/trpc.manage.repositorynode.RepositoryNodeInternalService/HeartbeatNode",
		`{"storage_node_id":"9","worker_version":"v1.2.3","capacity_bytes":100}`,
		ut.Header{Key: "X-Repository-Node-Token", Value: "node-secret"})
	if numberValue(out["code"]) != 0 {
		t.Fatalf("code = %v, body = %v", out["code"], out)
	}
	data, _ := out["data"].(map[string]any)
	if data["node_enabled"] != true || numberValue(data["next_heartbeat_seconds"]) != 30 {
		t.Fatalf("data = %v", data)
	}
}

func TestRepositoryNodeClaimMapsOldTaskSpec(t *testing.T) {
	useBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repository-node/tasks/claim" {
			t.Errorf("path = %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if numberValue(body["node_id"]) != 4 || numberValue(body["limit"]) != 1 {
			t.Errorf("body = %s", raw)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{` +
			`"id":71,"task_id":12,"type":"repository_sync","progress":0,` +
			`"payload":{"repository_id":33,"spec":{"repository_id":33,"arch":"x86_64"}}}]}}`))
	})

	out := callLegacy(t, "/trpc.manage.repositorynode.RepositoryNodeInternalService/ClaimTask",
		`{"storage_node_id":"4","worker_id":"worker-1","lease_seconds":30}`,
		ut.Header{Key: "X-Repository-Node-Token", Value: "node-secret"})
	data, _ := out["data"].(map[string]any)
	task, _ := data["task"].(map[string]any)
	if task == nil {
		t.Fatalf("data = %v", data)
	}
	if stringValue(task["task_id"]) != "71" || stringValue(task["repository_id"]) != "33" ||
		stringValue(task["storage_node_id"]) != "4" || numberValue(task["task_type"]) != 1 {
		t.Fatalf("task = %v", task)
	}
	if !strings.Contains(stringValue(task["payload_json"]), `"arch":"x86_64"`) {
		t.Fatalf("payload_json = %v", task["payload_json"])
	}
}

func TestRepositoryNodeClaimEmptyReturnsNullTask(t *testing.T) {
	useBackend(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
	})
	out := callLegacy(t, "/trpc.manage.repositorynode.RepositoryNodeInternalService/ClaimTask",
		`{"storage_node_id":"4","worker_id":"worker-1","lease_seconds":30}`,
		ut.Header{Key: "X-Repository-Node-Token", Value: "node-secret"})
	data, _ := out["data"].(map[string]any)
	if task, exists := data["task"]; !exists || task != nil {
		t.Fatalf("task = %v", data)
	}
}

func TestRepositoryNodePrepareCommitCallsCommitEndpoint(t *testing.T) {
	var sawStatus string
	useBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repository-node/tasks/71/commit" {
			t.Errorf("path = %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		sawStatus = stringValue(body["status"])
		_, _ = w.Write([]byte(`{"code":0,"data":{"task":{"id":12}}}`))
	})
	out := callLegacy(t, "/trpc.manage.repositorynode.RepositoryNodeInternalService/PrepareTaskCommit",
		`{"task_id":"71","worker_id":"worker-1","revision_id":"rev-9","storage_node_id":"4",`+
			`"manifest_sha256":"abc","package_count":3,"completion_status":5}`,
		ut.Header{Key: "X-Repository-Node-Token", Value: "node-secret"})
	if sawStatus != "success" {
		t.Fatalf("status = %q", sawStatus)
	}
	data, _ := out["data"].(map[string]any)
	if data["state"] != "success" || stringValue(data["revision_id"]) != "rev-9" ||
		len(stringValue(data["commit_token"])) != 64 {
		t.Fatalf("data = %v", data)
	}
}

func TestRepositoryNodeBootstrapExchangesEnrollmentToken(t *testing.T) {
	useBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repository-node/enroll" {
			t.Errorf("path = %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if stringValue(body["token"]) != "bootstrap-token" {
			t.Errorf("body = %s", raw)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"node_id":17,"node_token":"node-secret",` +
			`"name":"repo-a","project_id":2}}`))
	})
	out := callLegacy(t, "/trpc.manage.repositorynode.RepositoryNodeBootstrapService/BootstrapNode",
		`{"bootstrap_token":"bootstrap-token","architecture":"x86_64"}`)
	data, _ := out["data"].(map[string]any)
	if stringValue(data["storage_node_id"]) != "17" || stringValue(data["node_token"]) != "node-secret" {
		t.Fatalf("data = %v", data)
	}
}

func TestUnknownLegacyMethodReturnsErrorEnvelope(t *testing.T) {
	out := callLegacy(t, "/trpc.manage.repository.RepositoryService/NoSuchMethod", `{}`)
	if out["success"] != false || numberValue(out["return_code"]) == 0 {
		t.Fatalf("out = %v", out)
	}
}

func TestNormalizeLegacyBodyFlattensSpecAndAliases(t *testing.T) {
	body := map[string]any{
		"upstream_profile_id": "9",
		"spec": map[string]any{
			"project_id":               float64(3),
			"name":                     "profile-a",
			"architecture":             "REPOSITORY_ARCHITECTURE_X86_64",
			"default_include_packages": []any{"kernel*"},
			"supported_versions":       []any{"9"},
			"page_request":             map[string]any{"page_number": float64(2), "page_size": float64(50)},
		},
	}
	got := normalizeLegacyBody(body)
	if numberValue(got["project_id"]) != 3 || stringValue(got["profile_id"]) != "9" {
		t.Fatalf("got = %v", got)
	}
	if stringValue(got["arch"]) != "x86_64" || stringValue(got["product_version"]) != "9" {
		t.Fatalf("arch/product_version = %v", got)
	}
	if numberValue(got["page"]) != 2 || numberValue(got["page_size"]) != 50 {
		t.Fatalf("page = %v", got)
	}
	if _, exists := got["spec"]; exists {
		t.Fatalf("spec was not flattened: %v", got)
	}
}

func TestNormalizeLegacyBodyUserAlias(t *testing.T) {
	got := normalizeLegacyBody(map[string]any{"id": float64(1), "full_name": "Legacy Name"})
	if stringValue(got["display_name"]) != "Legacy Name" {
		t.Fatalf("display_name = %v (body %v)", got["display_name"], got)
	}
}

func TestLegacyPreviewRoundTripAndTamper(t *testing.T) {
	token, digest := encodeLegacyPreview(legacyPreviewPayload{
		Kind: "package_delete", RepositoryID: 7, PackageIDs: []uint64{1, 2},
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	payload, err := decodeLegacyPreview(token, digest)
	if err != nil || payload.Kind != "package_delete" || payload.RepositoryID != 7 {
		t.Fatalf("decode = %+v err %v", payload, err)
	}
	if _, err := decodeLegacyPreview(token, "deadbeef"); err == nil {
		t.Fatal("digest mismatch should fail")
	}
	expired, expiredDigest := encodeLegacyPreview(legacyPreviewPayload{
		Kind: "package_delete", ExpiresAt: time.Now().Add(-time.Minute).Unix(),
	})
	if _, err := decodeLegacyPreview(expired, expiredDigest); err == nil {
		t.Fatal("expired preview should fail")
	}
}

func TestLegacyRepositoryEnumMapping(t *testing.T) {
	cases := []struct {
		value any
		want  string
	}{
		{float64(1), "baseline"}, {"REPOSITORY_TYPE_PRIVATE", "private"},
	}
	for _, item := range cases {
		if got := legacyRepoType(item.value); got != item.want {
			t.Errorf("legacyRepoType(%v) = %q, want %q", item.value, got, item.want)
		}
	}
	if got := legacyGPGPolicy(float64(4)); got != "enforce" {
		t.Errorf("legacyGPGPolicy(4) = %q", got)
	}
	if got := legacyGPGPolicy("REPOSITORY_GPG_POLICY_VERIFY_PACKAGE"); got != "verify_package" {
		t.Errorf("legacyGPGPolicy(string) = %q", got)
	}
	if got := legacySyncMode(float64(2)); got != "append" {
		t.Errorf("legacySyncMode(2) = %q", got)
	}
}

// TestAlternatePrefix：/trpc.manage.* 与 /trpc.ocmanager.* 双前缀互换
// （兼容入口双收的品牌面判据）。
func TestAlternatePrefix(t *testing.T) {
	cases := map[string]string{
		"/trpc.manage.common.NullService":              "/trpc.ocmanager.common.NullService",
		"/trpc.ocmanager.repository.RepositoryService": "/trpc.manage.repository.RepositoryService",
		"/trpc.unknown.Prefix":                         "",
	}
	for in, want := range cases {
		if got := alternatePrefix(in); got != want {
			t.Fatalf("alternatePrefix(%q) = %q, want %q", in, got, want)
		}
	}
}
