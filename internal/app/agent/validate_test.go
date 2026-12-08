package agent

import (
	"strings"
	"testing"
)

// 字段长度校验必须与 agents 表列宽一致：SQLite 不校验，换 MySQL 会 1406。
func TestValidateManualInputLength(t *testing.T) {
	atLimit := ManualInput{
		Hostname:   strings.Repeat("h", 128),
		IP:         strings.Repeat("1", 64),
		Maintainer: strings.Repeat("m", 255),
	}
	if err := validateManualInput(atLimit); err != nil {
		t.Errorf("boundary values should pass, got %v", err)
	}

	cases := []struct {
		name string
		in   ManualInput
	}{
		{"hostname", ManualInput{Hostname: strings.Repeat("h", 129)}},
		{"ip", ManualInput{IP: strings.Repeat("1", 65)}},
		{"asset_id", ManualInput{AssetID: strings.Repeat("a", 65)}},
		{"sn", ManualInput{SN: strings.Repeat("s", 129)}},
		{"maintainer", ManualInput{Maintainer: strings.Repeat("m", 256)}},
	}
	for _, c := range cases {
		if err := validateManualInput(c.in); err == nil {
			t.Errorf("%s over limit should be rejected", c.name)
		}
	}
}

func TestValidateAssetUpdateLength(t *testing.T) {
	longIP := strings.Repeat("1", 65)
	if err := validateAssetUpdate(AssetUpdate{IP: &longIP}); err == nil {
		t.Error("over-long ip should be rejected")
	}
	zero := ""
	if err := validateAssetUpdate(AssetUpdate{IP: &zero, Hostname: nil}); err != nil {
		t.Errorf("clearing a field should pass, got %v", err)
	}
}
