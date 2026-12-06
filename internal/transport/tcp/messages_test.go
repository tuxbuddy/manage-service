package tcp

import (
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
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
}
