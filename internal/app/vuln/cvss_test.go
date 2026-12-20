package vuln

import "testing"

// 规范向量 fixtures：分数取自 FIRST/NVD 公开条目（base score 与时间/环境
// metric 无关，向量里带 E:P 等时间位的例子（如 OCSA 公告）也必须算对）。
func TestParseCVSS3Vector(t *testing.T) {
	cases := []struct {
		vector   string
		score    float64
		severity string
	}{
		{"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", 9.8, "CRITICAL"},             // 经典 9.8
		{"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:C/C:H/I:H/A:H", 10.0, "CRITICAL"},            // S:C 封顶 10
		{"CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:U/C:H/I:H/A:H", 8.8, "HIGH"},                 // PR:L
		{"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:L/I:N/A:N", 5.3, "MEDIUM"},               // 单 C:L
		{"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H", 7.5, "HIGH"},                 // 单 A:H
		{"CVSS:3.1/AV:L/AC:L/PR:L/UI:N/S:U/C:H/I:N/A:N", 5.5, "MEDIUM"},               // AV:L
		{"CVSS:3.1/AV:N/AC:L/PR:N/UI:R/S:U/C:L/I:L/A:N", 5.4, "MEDIUM"},               // OCSA 公告示例（带 E:P 时间位）
		{"CVSS:3.1/AV:N/AC:L/PR:N/UI:R/S:U/C:L/I:L/A:N/E:P/RL:O/RC:C", 5.4, "MEDIUM"}, // 同上 + 显式时间位
		{"CVSS:3.0/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", 9.8, "CRITICAL"},             // 3.0 同公式
	}
	for _, tc := range cases {
		score, severity, ok := ParseCVSS3Vector(tc.vector)
		if !ok {
			t.Fatalf("ParseCVSS3Vector(%q) not ok", tc.vector)
		}
		if score != tc.score || severity != tc.severity {
			t.Fatalf("ParseCVSS3Vector(%q) = (%v,%v), want (%v,%v)", tc.vector, score, severity, tc.score, tc.severity)
		}
	}
	// 拒绝：非 3.x 版本、缺关键 metric、非法值。
	for _, bad := range []string{
		"CVSS:2.0/AV:N/AC:L/Au:N/C:C/I:C/A:C",
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H",
		"CVSS:3.1/AV:X/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		"AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		"",
	} {
		if _, _, ok := ParseCVSS3Vector(bad); ok {
			t.Fatalf("ParseCVSS3Vector(%q) should fail", bad)
		}
	}
}

// D2 接线：database_specific 缺失时从 severity[] 的 CVSS_V3 向量本地算分。
func TestSeverityFromOSVVector(t *testing.T) {
	vuln := &osvVuln{
		ID: "GHSA-cvss-only",
		Severity: []osvSeverity{
			{Type: "CVSS_V3", Score: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"},
		},
	}
	if got := normalizeSeverity(vuln); got != "CRITICAL" {
		t.Fatalf("normalizeSeverity = %q, want CRITICAL", got)
	}
	// database_specific 仍优先。
	vuln.DatabaseSpecific = map[string]any{"severity": "low"}
	if got := normalizeSeverity(vuln); got != "LOW" {
		t.Fatalf("normalizeSeverity with db-specific = %q, want LOW", got)
	}
	// CVSS 2.0 向量不解析 → UNKNOWN。
	vuln2 := &osvVuln{ID: "GHSA-v2", Severity: []osvSeverity{{Type: "CVSS_V2", Score: "AV:N/AC:L/Au:N/C:C/I:C/A:C"}}}
	if got := normalizeSeverity(vuln2); got != "UNKNOWN" {
		t.Fatalf("normalizeSeverity cvss2 = %q, want UNKNOWN", got)
	}
}
