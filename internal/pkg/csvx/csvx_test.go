// csvx_test.go issue #72：经典 CSV 公式注入 payload 的中和行为。
package csvx

import (
	"encoding/csv"
	"strings"
	"testing"
)

// TestSafeNeutralizesClassicPayloads OWASP 经典 payload：中和后必须以 ' 开头。
func TestSafeNeutralizesClassicPayloads(t *testing.T) {
	payloads := []string{
		"=cmd|' /C calc'!A0", // issue #72 实测形态
		"=1+1",
		"+1+1",
		"-2+3",
		"@SUM(A1:A9)",
		"=HYPERLINK(\"http://evil\",\"click\")",
		"\t=1+1",           // Tab 开头
		"\r=1+1",           // CR 开头
		"\n=1+1",           // LF 开头
		"  =1+1",           // 空白后跟公式符（导入时可能被 trim）
		" \t+cmd|' /C calc'",
	}
	for _, p := range payloads {
		got := Safe(p)
		if !strings.HasPrefix(got, "'") {
			t.Errorf("Safe(%q) = %q, want leading apostrophe", p, got)
		}
		if got != "'"+p {
			t.Errorf("Safe(%q) = %q, want %q（只加前缀，不改写内容）", p, got, "'"+p)
		}
	}
}

// TestSafeKeepsInnocentValues 正常值原样返回（导出内容不被改写）。
func TestSafeKeepsInnocentValues(t *testing.T) {
	innocent := []string{
		"",
		"node-a.example.com",
		"10.0.0.11",
		"aa:bb:cc:dd:ee:01",
		"2",                       // 纯数字
		"2026-12-14 10:00:00",     // 日期（中缀 - 不是前缀）
		"Ubuntu 24.04.5 LTS",
		"生产-运维部",               // 中文
		"dev/prod",                // 斜杠
	}
	for _, v := range innocent {
		if got := Safe(v); got != v {
			t.Errorf("Safe(%q) = %q, want unchanged", v, got)
		}
	}
}

// TestHasFormulaPrefix 判据边界：源头校验（注册/导入）与导出共用。
func TestHasFormulaPrefix(t *testing.T) {
	danger := []string{"=x", "+x", "-x", "@x", "\tx", "\rx", " =x"}
	for _, v := range danger {
		if !HasFormulaPrefix(v) {
			t.Errorf("HasFormulaPrefix(%q) = false, want true", v)
		}
	}
	safe := []string{"", "x", "x=y", "5-3", "a@b", " 中文"}
	for _, v := range safe {
		if HasFormulaPrefix(v) {
			t.Errorf("HasFormulaPrefix(%q) = true, want false", v)
		}
	}
}

// TestRowThroughEncodingCSV 端到端：中和后的行经 encoding/csv 写出再读回，
// 单元格仍以 ' 开头（引号转义与公式中和两层互不破坏）。
func TestRowThroughEncodingCSV(t *testing.T) {
	var buf strings.Builder
	w := csv.NewWriter(&buf)
	orig := []string{"id", "hostname", "ip"}
	if err := w.Write(Row(orig...)); err != nil {
		t.Fatalf("write header: %v", err)
	}
	row := []string{"1", "=cmd|' /C calc'!A0", "10.0.0.11"}
	if err := w.Write(Row(row...)); err != nil {
		t.Fatalf("write row: %v", err)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	r := csv.NewReader(strings.NewReader(buf.String()))
	records, err := r.ReadAll()
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	if got := records[1][1]; got != "'"+row[1] {
		t.Fatalf("hostname cell = %q, want %q", got, "'"+row[1])
	}
	if records[1][2] != "10.0.0.11" {
		t.Fatalf("ip cell = %q, want unchanged", records[1][2])
	}
}
