package integration

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/oekit/logx"
	"github.com/tuxbuddy/manage-service/internal/protocol"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	tcpgw "github.com/tuxbuddy/manage-service/internal/transport/tcp"
)

func TestLegacyTCPPluginDataSmallAndLarge(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	port := freeTCPPort(t)
	cfg := &conf.Config{Agent: conf.AgentConfig{TCPListenAddr: fmt.Sprintf("127.0.0.1:%d", port)}}
	go func() {
		_ = tcpgw.Run(ctx, cfg, agentsvc.NewService(), logx.NewStdLogger("test", logx.LevelError))
	}()

	conn := dialTCP(t, port)
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	smallPayload := buildPluginData(t, 1)
	smallReq := appendBytesLocal(nil, 1, appendVarintLocal(nil, 1, e.agent.ID))
	smallReq = appendBytesLocal(smallReq, 2, smallPayload)
	smallReq = appendVarintLocal(smallReq, 4, 42)
	if err := protocol.Encode(conn, &protocol.Frame{Type: protocol.TypeDataSmall,
		Version: protocol.ProtocolVersion, SeqID: 42, Payload: smallReq}); err != nil {
		t.Fatal(err)
	}
	ack, err := protocol.Decode(conn)
	if err != nil || ack.Type != protocol.TypeDataSmallResp {
		t.Fatalf("small ack = %v err=%v", ack, err)
	}
	if fieldVarintLocal(ack.Payload, 2) != 1 || fieldVarintLocal(ack.Payload, 1) != 42 {
		t.Fatalf("small ack payload = %x", ack.Payload)
	}
	assertPluginRows(t, e.agent.ID, 1)

	// 大数据：同一份 PluginData 重复塞入较多指标，触发多分片。
	largePayload := buildPluginData(t, 4000)
	sum := md5.Sum(largePayload)
	reqNew := appendBytesLocal(nil, 1, appendVarintLocal(nil, 1, e.agent.ID))
	reqNew = appendVarintLocal(reqNew, 3, 7)
	reqNew = appendVarintLocal(reqNew, 4, uint64(len(largePayload)))
	reqNew = appendStringLocal(reqNew, 5, hex.EncodeToString(sum[:]))
	if err := protocol.Encode(conn, &protocol.Frame{Type: protocol.TypeDataReqNew,
		Version: protocol.ProtocolVersion, SeqID: 100, Payload: reqNew}); err != nil {
		t.Fatal(err)
	}
	first, err := protocol.Decode(conn)
	if err != nil || first.Type != protocol.TypeDataReqNewResp {
		t.Fatalf("req new resp = %v err=%v", first, err)
	}
	taskID := fieldVarintLocal(first.Payload, 2)
	if taskID == 0 {
		t.Fatalf("task id = 0 payload=%x", first.Payload)
	}
	require, err := protocol.Decode(conn)
	if err != nil || require.Type != protocol.TypeDataRequireFrag {
		t.Fatalf("require = %v err=%v", require, err)
	}
	offset := fieldVarintLocal(require.Payload, 2)
	size := uint32(fieldVarintLocal(require.Payload, 3))
	fragID := fieldVarintLocal(require.Payload, 4)
	for {
		end := offset + uint64(size)
		if end > uint64(len(largePayload)) {
			end = uint64(len(largePayload))
		}
		frag := appendBytesLocal(nil, 1, appendVarintLocal(nil, 1, e.agent.ID))
		frag = appendVarintLocal(frag, 2, taskID)
		frag = appendVarintLocal(frag, 3, offset)
		frag = appendVarintLocal(frag, 4, uint64(size))
		frag = appendVarintLocal(frag, 5, fragID)
		frag = appendBytesLocal(frag, 6, largePayload[offset:end])
		if err := protocol.Encode(conn, &protocol.Frame{Type: protocol.TypeDataUploadFrag,
			Version: protocol.ProtocolVersion, SeqID: 101, Payload: frag}); err != nil {
			t.Fatal(err)
		}
		ackFrame, err := protocol.Decode(conn)
		if err != nil || ackFrame.Type != protocol.TypeDataUploadFragResp {
			t.Fatalf("frag ack = %v err=%v", ackFrame, err)
		}
		status := fieldVarintLocal(ackFrame.Payload, 1)
		if status == 3 { // FINISH
			break
		}
		if status != 2 {
			t.Fatalf("unexpected frag status %d payload=%x", status, ackFrame.Payload)
		}
		next, err := protocol.Decode(conn)
		if err != nil || next.Type != protocol.TypeDataRequireFrag {
			t.Fatalf("next require = %v err=%v", next, err)
		}
		offset = fieldVarintLocal(next.Payload, 2)
		size = uint32(fieldVarintLocal(next.Payload, 3))
		fragID = fieldVarintLocal(next.Payload, 4)
		if fragID > 10000 {
			t.Fatal("fragment loop runaway")
		}
	}
	finish, err := protocol.Decode(conn)
	if err != nil || finish.Type != protocol.TypeDataFinish {
		t.Fatalf("finish = %v err=%v", finish, err)
	}
	rows, err := dao.NewPluginDataRepository().List(context.Background(), e.agent.ID, "sysinfo_collector", "modules", "", 5000)
	if err != nil || len(rows) < 4000 {
		t.Fatalf("large plugin rows = %d err=%v", len(rows), err)
	}
	inventory, err := instancesvc.NewService().GetInventory(context.Background(), e.admin, e.agent.ID)
	if err != nil || len(inventory.Patches) < 4000 {
		t.Fatalf("inventory patches = %d err=%v", len(inventory.Patches), err)
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func dialTCP(t *testing.T, port int) net.Conn {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 40; attempt++ {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			return conn
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("dial gateway: %v", lastErr)
	return nil
}

func assertPluginRows(t *testing.T, agentID uint64, want int) {
	t.Helper()
	rows, err := dao.NewPluginDataRepository().List(context.Background(), agentID, "sysinfo_collector", "modules", "", 100)
	if err != nil || len(rows) != want {
		t.Fatalf("plugin rows = %d want %d err=%v", len(rows), want, err)
	}
}

func buildPluginData(t *testing.T, count int) []byte {
	t.Helper()
	metricsData := []byte{}
	metricsData = protowire.AppendTag(metricsData, 1, protowire.Fixed64Type)
	metricsData = protowire.AppendFixed64(metricsData, uint64(time.Now().UnixNano()))
	for i := 0; i < count; i++ {
		metric := appendStringLocal(nil, 1, "module")
		metric = appendStringLocal(metric, 9, fmt.Sprintf("module_%d", i))
		metric = appendBytesLocal(metric, 12, func() []byte {
			entry := appendStringLocal(nil, 1, "status")
			return appendStringLocal(entry, 2, "Live")
		}())
		group := appendStringLocal(nil, 1, "modules")
		group = appendBytesLocal(group, 10, metric)
		metricsData = appendBytesLocal(metricsData, 10, group)
	}
	plugin := appendStringLocal(nil, 1, "sysinfo_collector")
	plugin = appendStringLocal(plugin, 2, "v1")
	plugin = appendVarintLocal(plugin, 10, 1)
	plugin = appendBytesLocal(plugin, 11, metricsData)

	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	if _, err := writer.Write(plugin); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func appendBytesLocal(out []byte, number protowire.Number, value []byte) []byte {
	out = protowire.AppendTag(out, number, protowire.BytesType)
	return protowire.AppendBytes(out, value)
}

func appendStringLocal(out []byte, number protowire.Number, value string) []byte {
	out = protowire.AppendTag(out, number, protowire.BytesType)
	return protowire.AppendString(out, value)
}

func appendVarintLocal(out []byte, number protowire.Number, value uint64) []byte {
	out = protowire.AppendTag(out, number, protowire.VarintType)
	return protowire.AppendVarint(out, value)
}

func fieldVarintLocal(payload []byte, field protowire.Number) uint64 {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return 0
		}
		payload = payload[n:]
		if wireType == protowire.VarintType {
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return 0
			}
			if number == field {
				return value
			}
			payload = payload[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(number, wireType, payload)
		if m < 0 {
			return 0
		}
		payload = payload[m:]
	}
	return 0
}
