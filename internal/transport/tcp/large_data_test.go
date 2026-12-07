package tcp

import (
	"crypto/md5"
	"encoding/hex"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestEncodeDecodeLargeDataFrames(t *testing.T) {
	payload := encodeReqNewForTest(77, 9, 100, "abc")
	req, ok := decodeReqNew(payload)
	if !ok || req.agentID != 77 || req.dataID != 9 || req.totalSize != 100 || req.md5 != "abc" {
		t.Fatalf("req new = %+v ok=%v", req, ok)
	}

	frag := encodeUploadFragForTest(77, 9, 0, 10, 0, []byte("0123456789"))
	decoded, ok := decodeUploadFrag(frag)
	if !ok || decoded.taskID != 9 || decoded.size != 10 || decoded.fragmentID != 0 ||
		string(decoded.data) != "0123456789" {
		t.Fatalf("upload frag = %+v ok=%v", decoded, ok)
	}

	resp := encodeSessionResp(sessionRequireFragment, 9, 0, 10, 0, "")
	if fieldVarint(resp, 1) != sessionRequireFragment || fieldVarint(resp, 2) != 9 ||
		fieldVarint(resp, 4) != 10 {
		t.Fatalf("session resp decode failed")
	}
	if fieldVarint(encodeRequireFrag(9, 10, 5, 1), 4) != 1 {
		t.Fatalf("require frag decode failed")
	}
	if fieldString(encodeRestart(9, 3, "boom"), 3) != "boom" {
		t.Fatalf("restart decode failed")
	}
}

func TestAssembleLargeSession(t *testing.T) {
	data := []byte("hello large data payload")
	sum := md5.Sum(data)
	session := &largeSession{
		totalSize: uint64(len(data)), md5: hex.EncodeToString(sum[:]),
		fragSize: 8, fragCount: uint64((len(data) + 7) / 8),
		fragments: map[uint64][]byte{},
	}
	for index := uint64(0); index < session.fragCount; index++ {
		start := index * uint64(session.fragSize)
		end := start + uint64(session.fragSize)
		if end > uint64(len(data)) {
			end = uint64(len(data))
		}
		session.fragments[index] = data[start:end]
	}
	out, err := assembleLarge(session)
	if err != nil || string(out) != string(data) {
		t.Fatalf("assemble = %q err=%v", out, err)
	}
	session.fragments[0] = []byte("bad")
	if _, err := assembleLarge(session); err == nil {
		t.Fatal("expected md5 mismatch")
	}
}

func TestLargeSessionCleanup(t *testing.T) {
	b := &bridge{large: map[uint64]*largeSession{
		1: {taskID: 1, lastSeen: time.Now().Add(-largeSessionTTL - time.Minute)},
		2: {taskID: 2, lastSeen: time.Now()},
	}}
	b.cleanupLargeSessions()
	if _, ok := b.large[1]; ok {
		t.Fatal("expired session not cleaned")
	}
	if _, ok := b.large[2]; !ok {
		t.Fatal("active session removed")
	}
}

func TestDecodeSmallDataRequest(t *testing.T) {
	body := encodePluginDataForTest()
	payload := encodeSmallDataForTest(77, 12345, body)
	req, ok := decodeSmallDataRequest(payload)
	if !ok || req.agentID != 77 || req.seqID != 12345 || string(req.payload) != string(body) {
		t.Fatalf("small request = %+v ok=%v", req, ok)
	}
}

func encodeReqNewForTest(agentID, dataID, total uint64, md5 string) []byte {
	out := appendBytes(nil, 1, encodeIdentityForTest(agentID))
	out = protowireVarint(out, 2, 0)
	out = protowireVarint(out, 3, dataID)
	out = protowireVarint(out, 4, total)
	out = appendString(out, 5, md5)
	out = protowireVarint(out, 6, 1)
	return out
}

func encodeUploadFragForTest(agentID, taskID, offset uint64, size uint32, fragmentID uint64, data []byte) []byte {
	out := appendBytes(nil, 1, encodeIdentityForTest(agentID))
	out = protowireVarint(out, 2, taskID)
	out = protowireVarint(out, 3, offset)
	out = protowireVarint(out, 4, uint64(size))
	out = protowireVarint(out, 5, fragmentID)
	out = appendBytes(out, 6, data)
	return out
}

func encodeIdentityForTest(agentID uint64) []byte {
	return protowireVarint(nil, 1, agentID)
}

func encodeSmallDataForTest(agentID, seqID uint64, body []byte) []byte {
	out := appendBytes(nil, 1, encodeIdentityForTest(agentID))
	out = appendBytes(out, 2, body)
	out = protowireVarint(out, 4, seqID)
	return out
}

func encodePluginDataForTest() []byte {
	out := appendString(nil, 1, "sysinfo_collector")
	out = appendString(out, 2, "v1")
	return out
}

func protowireVarint(out []byte, number int, value uint64) []byte {
	out = protowire.AppendTag(out, protowire.Number(number), protowire.VarintType)
	return protowire.AppendVarint(out, value)
}
