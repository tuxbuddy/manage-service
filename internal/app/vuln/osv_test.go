package vuln

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEcosystemFor(t *testing.T) {
	cases := []struct {
		family, version, want string
		ok                    bool
	}{
		{"ubuntu", "24.04", "Ubuntu:24.04", true},
		{"Ubuntu", "22.04", "Ubuntu:22.04", true},
		{"debian", "12", "Debian:12", true},
		{"rocky", "9.3", "Rocky Linux:9", true},
		{"almalinux", "10.0", "AlmaLinux:10", true},
		// 第一期显式不支持：无数据源不能静默漏扫。
		{"centos", "7", "", false},
		{"opencloudos", "9.6", "", false},
		{"kylin", "V10SP3", "", false},
		{"rhel", "9.4", "", false},
		{"ubuntu", "", "", false},
		{"", "24.04", "", false},
	}
	for _, tc := range cases {
		got, ok := ecosystemFor(tc.family, tc.version)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("ecosystemFor(%q,%q) = (%q,%v), want (%q,%v)", tc.family, tc.version, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPackageVersion(t *testing.T) {
	cases := []struct {
		version, release, want string
	}{
		{"1.2", "3+deb12u1", "1.2-3+deb12u1"}, // dpkg 完整版本还原
		{"6.6.0", "19.0.v2410.ky11", "6.6.0-19.0.v2410.ky11"},
		{"1.0", "", "1.0"},
		{"", "el9", "el9"},
		{" 1.2 ", " 3 ", "1.2-3"},
	}
	for _, tc := range cases {
		if got := packageVersion(tc.version, tc.release); got != tc.want {
			t.Fatalf("packageVersion(%q,%q) = %q, want %q", tc.version, tc.release, got, tc.want)
		}
	}
}

func TestNormalizeSeverityAndFixed(t *testing.T) {
	vuln := &osvVuln{
		ID: "GHSA-x", Aliases: []string{"CVE-2026-1234", "GHSA-x"},
		Summary:          "  heap overflow in curl  ",
		DatabaseSpecific: map[string]any{"severity": "moderate"},
		Affected: []osvAffected{
			{Package: osvPackage{Name: "curl", Ecosystem: "Ubuntu:24.04"}, Ranges: []osvRange{
				{Events: []map[string]any{{"introduced": "0"}, {"fixed": "8.5.0-2ubuntu10.4"}}},
			}},
			{Package: osvPackage{Name: "curl", Ecosystem: "Debian:12"}, Ranges: []osvRange{
				{Events: []map[string]any{{"fixed": "7.88.1-10+deb12u8"}}},
			}},
		},
	}
	if got := normalizeSeverity(vuln); got != "MEDIUM" {
		t.Fatalf("severity = %q, want MEDIUM", got)
	}
	if got := severityBucket("important"); got != "HIGH" {
		t.Fatalf("bucket(important) = %q, want HIGH", got)
	}
	if got := severityBucket("nonsense"); got != "UNKNOWN" {
		t.Fatalf("bucket(nonsense) = %q, want UNKNOWN", got)
	}
	if got := cveAlias(vuln); got != "CVE-2026-1234" {
		t.Fatalf("cveAlias = %q", got)
	}
	// 修复版本只认查询生态精确一致的条目。
	if got := fixedVersionFor(vuln, "Ubuntu:24.04", "curl"); got != "8.5.0-2ubuntu10.4" {
		t.Fatalf("fixed = %q", got)
	}
	if got := fixedVersionFor(vuln, "Debian:12", "curl"); got != "7.88.1-10+deb12u8" {
		t.Fatalf("fixed debian = %q", got)
	}
	if got := fixedVersionFor(vuln, "Rocky Linux:9", "curl"); got != "" {
		t.Fatalf("fixed cross-ecosystem should be empty, got %q", got)
	}
}

func TestOSVClientQueryBatch(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v1/querybatch" {
			t.Errorf("path = %q", r.URL.Path)
		}
		var body struct {
			Queries []osvQuery `json:"queries"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Queries) != 2 || body.Queries[0].Package.Ecosystem != "Ubuntu:24.04" {
			t.Errorf("unexpected queries: %+v", body.Queries)
		}
		if requests == 1 {
			// 首次 429 → 客户端退避后重试。
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": [][]*osvVuln{
				{{ID: "GHSA-1", Aliases: []string{"CVE-2026-1"}}},
				nil,
			},
		})
	}))
	defer srv.Close()

	client := newOSVClient(srv.URL+"/v1", 5*time.Second)
	results, err := client.QueryBatch(context.Background(), []osvQuery{
		{Package: osvPackage{Name: "curl", Ecosystem: "Ubuntu:24.04"}, Version: "8.5.0-2"},
		{Package: osvPackage{Name: "bash", Ecosystem: "Ubuntu:24.04"}, Version: "5.2"},
	})
	if err != nil {
		t.Fatalf("querybatch: %v", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2 (one retry after 429)", requests)
	}
	if len(results) != 2 || len(results[0]) != 1 || results[1] != nil {
		t.Fatalf("results misaligned: %+v", results)
	}
}

func TestOSVClientServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	client := newOSVClient(srv.URL+"/v1", 2*time.Second)
	if _, err := client.QueryBatch(context.Background(), []osvQuery{{}}); err == nil {
		t.Fatal("persistent 500 should fail")
	}
}
