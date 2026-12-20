package vuln

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// rpmvercmp 官方语义 fixtures（rpm 无隐式 pre-release：剩余段胜，仅 ~ 例外）。
func TestRpmVerCmp(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0", "2.0", -1},
		{"2.0", "2.0.1", -1},
		{"2.0.1", "2.0.1", 0},
		{"1.9", "1.10", -1},    // 数字段整数比
		{"1.05", "1.5", 0},     // 剥前导零保留一位：05 与 5 数值相等
		{"1.09", "1.9", 0},     // 同上
		{"1.5rc1", "1.5", 1},   // 剩余段胜（rpm 没有隐式 pre-release）
		{"1.0~rc1", "1.0", -1}, // ~ 段最老
		{"1.0", "1.rc1", 1},    // 数字段 > 字母段
		{"2.oc8.3", "3.oc8.3", -1},
		{"2.oc8.3", "2.oc8.3", 0},
		{"19.0.v2410.ky11", "20.0.v2410.ky11", -1},
	}
	for _, tc := range cases {
		if got := rpmvercmp(tc.a, tc.b); got != tc.want {
			t.Fatalf("rpmvercmp(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseAdvisoryNevra(t *testing.T) {
	cases := []struct {
		full                                string
		name, epoch, version, release, arch string
	}{
		{"pcs-0:0.10.18-2.oc8.3.aarch64", "pcs", "0", "0.10.18", "2.oc8.3", "aarch64"},
		{"python3-pip-0:9.0.1-1.oc8.noarch", "python3-pip", "0", "9.0.1", "1.oc8", "noarch"},
		{"kernel-core-0:6.6.0-19.0.v2410.ky11.x86_64", "kernel-core", "0", "6.6.0", "19.0.v2410.ky11", "x86_64"},
	}
	for _, tc := range cases {
		got, ok := parseAdvisoryNevra(tc.full)
		if !ok {
			t.Fatalf("parse %q failed", tc.full)
		}
		if got.Name != tc.name || got.Epoch != tc.epoch || got.Version != tc.version ||
			got.Release != tc.release || got.Arch != tc.arch {
			t.Fatalf("parse %q = %+v", tc.full, got)
		}
	}
	// 无法解析的形态显式失败（调用方跳过，不猜）。
	if _, ok := parseAdvisoryNevra("garbage"); ok {
		t.Fatal("garbage should not parse")
	}
	if _, ok := parseAdvisoryNevra(""); ok {
		t.Fatal("empty should not parse")
	}
}

// parseCSAF：真实公告结构 fixture（OCSA-2024:1112 形态）——产品树含产品版本
// 与架构分支，fixed 引用带产品前缀的 NEVRA，src 架构跳过。
func ocsaFixtureCSAF() *ocsaCSAF {
	var csaf ocsaCSAF
	raw := `{
	  "document": {"tracking": {"id": "OCSA-2024:1112", "current_release_date": "2024-12-12T18:01:14+08:00"},
	               "aggregate_severity": {"text": "Moderate"}},
	  "product_tree": {"branches": [
	    {"category": "vendor", "name": "Tencent", "branches": [
	      {"category": "product_family", "name": "OpenCloudOS", "branches": [
	        {"category": "product_name", "name": "OpenCloudOS (v. 8.10)",
	         "product": {"name": "OpenCloudOS (v. 8.10)", "product_id": "OC8-8.10"}}
	      ]}
	    ]},
	    {"category": "architecture", "name": "x86_64", "branches": [
	      {"category": "product_version", "name": "pcs-0:0.10.18-2.oc8.3.x86_64",
	       "product": {"name": "pcs-0:0.10.18-2.oc8.3.x86_64", "product_id": "pcs-0:0.10.18-2.oc8.3.x86_64"}},
	      {"category": "product_version", "name": "pcs-snmp-0:0.10.18-2.oc8.3.x86_64",
	       "product": {"name": "pcs-snmp-0:0.10.18-2.oc8.3.x86_64", "product_id": "pcs-snmp-0:0.10.18-2.oc8.3.x86_64"}}
	    ]},
	    {"category": "architecture", "name": "src", "branches": [
	      {"category": "product_version", "name": "pcs-0:0.10.18-2.oc8.3.src",
	       "product": {"name": "pcs-0:0.10.18-2.oc8.3.src", "product_id": "pcs-0:0.10.18-2.oc8.3.src"}}
	    ]}
	  ]},
	  "vulnerabilities": [
	    {"cve": "CVE-2024-21510",
	     "product_status": {"fixed": [
	       "OC8-8.10:pcs-0:0.10.18-2.oc8.3.x86_64",
	       "OC8-8.10:pcs-snmp-0:0.10.18-2.oc8.3.x86_64",
	       "OC8-8.10:pcs-0:0.10.18-2.oc8.3.src",
	       "OC9-9.6:pcs-0:0.10.18-4.oc9.x86_64"
	     ]},
	     "scores": [{"cvss_v3": {"baseSeverity": "MEDIUM"}}]}
	  ]
	}`
	if err := json.Unmarshal([]byte(raw), &csaf); err != nil {
		panic(err)
	}
	return &csaf
}

func TestParseCSAF(t *testing.T) {
	parsed, err := parseCSAF(ocsaFixtureCSAF(), "pcs security update")
	if err != nil {
		t.Fatalf("parseCSAF: %v", err)
	}
	if parsed.SAID != "OCSA-2024:1112" || parsed.Severity != "MEDIUM" {
		t.Fatalf("parsed header = %+v", parsed)
	}
	if !strings.Contains(parsed.PublishedAt.Format(time.RFC3339), "2024-12-12") {
		t.Fatalf("published = %v", parsed.PublishedAt)
	}
	// OC9 的引用不在 product_tree（fixture 只有 OC8 产品）→ 跳过；src 跳过。
	if len(parsed.Rows) != 2 {
		t.Fatalf("rows = %d, want 2 (pcs + pcs-snmp x86_64)", len(parsed.Rows))
	}
	row := parsed.Rows[0]
	if row.PackageName != "pcs" || row.FixedVersion != "0.10.18" || row.FixedRelease != "2.oc8.3" ||
		row.Arch != "x86_64" || row.CVEID != "CVE-2024-21510" || row.ProductID != "OC8-8.10" {
		t.Fatalf("row = %+v", row)
	}
}

// 全流程：opencloudos 节点在 OCSA 开启后走本地公告匹配；未升级的包产生
// source=ocsa 的发现，已升级的不产生；开关关闭时保持显式 unsupported 且零外呼。
func TestOCSAScanFlow(t *testing.T) {
	ingestCalls := 0
	svc, admin, projectID, _ := newVulnTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/querybatch"):
			var body struct {
				Queries []osvQuery `json:"queries"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"results": make([][]*osvVuln, len(body.Queries))})
		case strings.HasPrefix(r.URL.Path, "/v1/csaf/"):
			ingestCalls++
			if err := json.NewEncoder(w).Encode(ocsaFixtureCSAF()); err != nil {
				t.Errorf("encode csaf: %v", err)
			}
		case strings.HasPrefix(r.URL.Path, "/v1/advisories"):
			ingestCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "total_page": 1,
				"data": []map[string]any{{
					"sa_id": "OCSA-2024:1112", "severity": "moderate",
					"synopsis": "pcs security update", "product_series": "OC8",
					"publish_date": "2024-12-12T18:01:14+08:00",
				}},
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	debAgent := seedAgent(t, svc, projectID, "ubuntu", "24.04", []model.InstancePackage{
		{Name: "curl", Version: "8.5.0", Release: "2", Arch: "amd64", Source: "deb"},
	})
	_ = debAgent
	ocAgent := seedAgent(t, svc, projectID, "opencloudos", "8.10", []model.InstancePackage{
		{Name: "pcs", Version: "0.10.18", Release: "1.oc8.3", Arch: "x86_64", Source: "rpm"},      // 落后于修复版本 → 命中
		{Name: "bash", Version: "5.1.8", Release: "1.oc8", Arch: "x86_64", Source: "rpm"},         // 无公告 → 不命中
		{Name: "pcs-snmp", Version: "0.10.18", Release: "2.oc8.3", Arch: "x86_64", Source: "rpm"}, // 已升级 → 不命中
	})
	ctx := context.Background()

	// 开关缺省关：opencloudos 显式 unsupported、零 OCSA 外呼。
	if svc.OcsaEnabled() {
		t.Fatal("ocsa must default to disabled")
	}
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("trigger (disabled): %v", err)
	}
	run := waitRunFinished(t, svc, projectID)
	if run.Status != model.VulnScanSuccess || !strings.Contains(run.Message, "no source for opencloudos/8.10") {
		t.Fatalf("disabled run = %+v", run)
	}
	if ingestCalls != 0 {
		t.Fatalf("ocsa called %d times while disabled", ingestCalls)
	}

	// 开启后：ingest + 匹配。
	conf.GlobalConfig.Vuln.OcsaEnabled = true
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("trigger (enabled): %v", err)
	}
	run = waitRunFinished(t, svc, projectID)
	if run.Status != model.VulnScanSuccess || run.AgentsScanned != 2 {
		t.Fatalf("enabled run = %+v", run)
	}
	if run.FindingsNew != 1 {
		t.Fatalf("findings_new = %d, want 1", run.FindingsNew)
	}
	if ingestCalls == 0 {
		t.Fatal("ocsa endpoints must be called when enabled")
	}
	findings, err := svc.vulns.ListForAgent(ctx, ocAgent, true, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %v (err %v)", findings, err)
	}
	row := findings[0]
	if row.Source != "ocsa" || row.VulnerabilityID != "OCSA-2024:1112" || row.CVEID != "CVE-2024-21510" {
		t.Fatalf("finding identity = %+v", row)
	}
	if row.FixedVersion != "0.10.18-2.oc8.3" || row.Severity != "MEDIUM" || row.Ecosystem != "OC8-8.10" {
		t.Fatalf("finding detail = %+v", row)
	}

	// 节点升级后复扫 → resolved。
	if err := svc.inventory.Replace(ctx, ocAgent, []model.InstancePackage{
		{AgentID: ocAgent, Name: "pcs", Version: "0.10.18", Release: "2.oc8.3", Arch: "x86_64", Source: "rpm"},
		{AgentID: ocAgent, Name: "bash", Version: "5.1.8", Release: "1.oc8", Arch: "x86_64", Source: "rpm"},
	}, nil, nil, nil); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("retrigger: %v", err)
	}
	run = waitRunFinished(t, svc, projectID)
	if run.FindingsResolved != 1 {
		t.Fatalf("resolved = %d, want 1", run.FindingsResolved)
	}

	// 入库幂等：重复扫描不重复产生发现（ReplaceAdvisory 先删后插）。
	if _, err := svc.TriggerScan(ctx, admin, projectID); err != nil {
		t.Fatalf("retrigger2: %v", err)
	}
	run = waitRunFinished(t, svc, projectID)
	if run.FindingsNew != 0 || run.FindingsUpdated != 0 {
		t.Fatalf("idempotent rerun = new %d updated %d, want 0", run.FindingsNew, run.FindingsUpdated)
	}
	_ = fmt.Sprintf
}
