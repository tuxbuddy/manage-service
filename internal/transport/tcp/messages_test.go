package tcp

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
)

func encodeTestRegister(uuid, ip, mac string) []byte {
	var info []byte
	info = appendString(info, 1, uuid)
	info = appendString(info, 2, ip)
	info = appendString(info, 3, mac)
	out := protowire.AppendTag(nil, 1, protowire.BytesType)
	return protowire.AppendBytes(out, info)
}

func TestRegisterCodecRoundTrip(t *testing.T) {
	payload := encodeTestRegister("uuid-1", "10.0.0.1", "aa:bb:cc:dd:ee:01")
	uuid, ip, mac, err := decodeRegisterRequest(payload)
	if err != nil || uuid != "uuid-1" || ip != "10.0.0.1" || mac != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("decoded = %q/%q/%q err %v", uuid, ip, mac, err)
	}
	response := encodeRegisterResponse(true, 42, []byte("cert"), []byte("key"), []byte("ca"), "")
	// 解析响应字段，验证 protobuf 编码可被对端读取。
	success := fieldVarint(response, 1)
	agentID := fieldVarint(response, 2)
	cert, err := firstBytes(response, 3)
	if err != nil || success != 1 || agentID != 42 || string(cert) != "cert" {
		t.Fatalf("response success=%d id=%d cert=%q err=%v", success, agentID, cert, err)
	}
}

func TestHeartbeatCodec(t *testing.T) {
	var identity []byte
	identity = protowire.AppendTag(identity, 1, protowire.VarintType)
	identity = protowire.AppendVarint(identity, 7)
	payload := protowire.AppendTag(nil, 1, protowire.BytesType)
	payload = protowire.AppendBytes(payload, identity)
	payload = appendString(payload, 2, "1.2.3")
	agentID, version := decodeHeartbeatRequest(payload)
	if agentID != 7 || version != "1.2.3" {
		t.Fatalf("heartbeat = %d/%q", agentID, version)
	}
	if fieldVarint(encodeHeartbeatResponse(true), 1) != 1 {
		t.Fatal("heartbeat response not success")
	}
	// 老 agent 帧没有 system_info（field 5）：按「无块」处理。
	if raw := decodeHeartbeatSystemInfo(payload); raw != nil {
		t.Fatalf("system_info = %q, want nil for legacy frame", raw)
	}
}

// TestHeartbeatSystemInfoBlocks 新 agent 在 system_info（field 5）里携带
// #42/#43 观测块：解码 + 解析闭环，字段与 HTTP 心跳体同形。
func TestHeartbeatSystemInfoBlocks(t *testing.T) {
	const statsJSON = `[{"mechanism":"report_spool","used_entries":12,"used_bytes":4096,` +
		`"dropped_total":3,"evicted_total":1,"degraded":true,"watermark":false}]`
	const edgeJSON = `{"offline":true,"offline_windows_total":4,` +
		`"last_window_start":1765000000,"local_plan_runs_total":7,"replayed_total":42}`
	blob := `{"persistence_stats":` + statsJSON + `,"edge":` + edgeJSON + `}`

	var identity []byte
	identity = protowire.AppendTag(identity, 1, protowire.VarintType)
	identity = protowire.AppendVarint(identity, 7)
	payload := protowire.AppendTag(nil, 1, protowire.BytesType)
	payload = protowire.AppendBytes(payload, identity)
	payload = appendString(payload, 2, "1.2.3")
	payload = appendString(payload, 5, blob)

	agentID, version := decodeHeartbeatRequest(payload)
	if agentID != 7 || version != "1.2.3" {
		t.Fatalf("heartbeat = %d/%q", agentID, version)
	}
	raw := decodeHeartbeatSystemInfo(payload)
	if string(raw) != blob {
		t.Fatalf("system_info = %q, want %q", raw, blob)
	}
	blocks := agentsvc.ParseHeartbeatBlocks(raw)
	if blocks == nil {
		t.Fatal("ParseHeartbeatBlocks = nil")
	}
	if !strings.Contains(string(blocks.PersistenceStats), `"dropped_total":3`) ||
		!strings.Contains(string(blocks.Edge), `"replayed_total":42`) {
		t.Fatalf("blocks 丢字段: stats=%s edge=%s", blocks.PersistenceStats, blocks.Edge)
	}

	// 坏 JSON 的 system_info：解析按「无块」容忍，不影响心跳解码。
	var identity2 []byte
	identity2 = protowire.AppendTag(identity2, 1, protowire.VarintType)
	identity2 = protowire.AppendVarint(identity2, 7)
	badPayload := protowire.AppendTag(nil, 1, protowire.BytesType)
	badPayload = protowire.AppendBytes(badPayload, identity2)
	badPayload = appendString(badPayload, 5, "{not-json")
	if agentID, _ := decodeHeartbeatRequest(badPayload); agentID != 7 {
		t.Fatalf("agentID = %d, want 7", agentID)
	}
	if blocks := agentsvc.ParseHeartbeatBlocks(decodeHeartbeatSystemInfo(badPayload)); blocks != nil {
		t.Fatalf("坏 JSON 应按无块处理, got %+v", blocks)
	}
}
