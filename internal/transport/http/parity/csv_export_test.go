// csv_export_test.go issue #72：主机 CSV 导出的公式注入中和——
// hostname / maintainer 为 agent 自报或批量导入的外部可控输入，
// 导出行必须对 = + - @ Tab CR 前缀加 ' 中和。
package parity

import (
	"encoding/csv"
	"strings"
	"testing"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
)

func TestAgentsCSVNeutralizesFormulaCells(t *testing.T) {
	views := []*agentsvc.View{
		{
			ID: 1, AgentUUID: "uuid-1",
			Hostname:       "=cmd|' /C calc'!A0", // issue #72 经典 payload
			IP:             "10.0.0.11",
			MAC:            "aa:bb:cc:dd:ee:01",
			Maintainer:     "=1+1",
			MaintainerBak:  "@SUM(A1)",
			AssetID:        "-asset-1",
			Status:         "allowed",
			Online:         "online",
			AgentVersion:   "0.1.0",
		},
		{
			ID: 2, AgentUUID: "uuid-2",
			Hostname: "node-b", IP: "10.0.0.12", MAC: "aa:bb:cc:dd:ee:02",
			Status: "allowed", Online: "offline", AgentVersion: "0.1.0",
		},
	}

	records, err := csv.NewReader(strings.NewReader(agentsCSV(views))).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("records = %d, want header + 2 rows", len(records))
	}

	const (
		colHostname      = 2
		colAssetID       = 5
		colMaintainer    = 13
		colMaintainerBak = 14
	)
	row1 := records[1]
	if !strings.HasPrefix(row1[colHostname], "'") {
		t.Fatalf("hostname cell = %q, want leading apostrophe", row1[colHostname])
	}
	if row1[colHostname] != "'"+views[0].Hostname {
		t.Fatalf("hostname cell = %q, want %q", row1[colHostname], "'"+views[0].Hostname)
	}
	if !strings.HasPrefix(row1[colMaintainer], "'") || row1[colMaintainer] != "'=1+1" {
		t.Fatalf("maintainer cell = %q, want '=1+1", row1[colMaintainer])
	}
	if !strings.HasPrefix(row1[colMaintainerBak], "'") {
		t.Fatalf("maintainer_bak cell = %q, want leading apostrophe", row1[colMaintainerBak])
	}
	if !strings.HasPrefix(row1[colAssetID], "'") {
		t.Fatalf("asset_id cell = %q, want leading apostrophe", row1[colAssetID])
	}
	// 普通行不受影响。
	row2 := records[2]
	if row2[colHostname] != "node-b" || row2[0] != "2" {
		t.Fatalf("innocent row rewritten: %+v", row2)
	}
}
