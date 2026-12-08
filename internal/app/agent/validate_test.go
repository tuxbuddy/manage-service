package agent

import (
	"strings"
	"testing"
)

// 字段长度校验必须与 agents 表列宽一致：SQLite 不校验，换 MySQL 会 1406。
func TestValidateManualInputLength(t *testing.T) {
	// IP 用合法值（合法 IPv4/IPv6 最长 45 字符，撞不到 64 的列宽上限）。
	atLimit := ManualInput{
		Hostname:   strings.Repeat("h", 128),
		IP:         "2001:db8::1",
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

func TestValidationFormats(t *testing.T) {
	good := []ManualInput{
		{IP: "10.60.226.43"},
		{IP: "2001:db8::1"},
		{MAC: "52:54:00:AB:CD:EF"},
		{MAC: "52-54-00-ab-cd-ef"},
		{MAC: "525400abcdef"},
		{ServerSubType: "physical"},
		{ServerSubType: "VIRTUAL"},
		{ServerSubType: ""},
	}
	for _, in := range good {
		if err := validateManualInput(in); err != nil {
			t.Errorf("valid input %+v rejected: %v", in, err)
		}
	}
	bad := []ManualInput{
		{IP: "999.999.999.999"},
		{IP: "not-an-ip"},
		{MAC: "zz:zz:zz:zz:zz:zz"},
		{MAC: "52:54:00"},
		{ServerSubType: "container"},
	}
	for _, in := range bad {
		if err := validateManualInput(in); err == nil {
			t.Errorf("invalid input %+v accepted", in)
		}
	}
}
