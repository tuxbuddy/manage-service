// Command legacy-tcp-probe 模拟存量旧版 agent 的旧 TCP 帧协议：
// 建立连接 → REGISTER → HEARTBEAT → 校验响应。用于端到端验证兼容网关。
package main

import (
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"math"
	"net"
	"os"
	"time"

	"github.com/tuxbuddy/manage-service/internal/protocol"
	"google.golang.org/protobuf/encoding/protowire"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19090", "兼容网关地址")
	uuid := flag.String("uuid", "legacy-probe-uuid", "agent uuid")
	ip := flag.String("ip", "10.8.8.8", "agent IP")
	mac := flag.String("mac", "02:11:22:33:44:55", "agent MAC")
	useTLS := flag.Bool("tls", false, "使用 TLS 连接")
	insecure := flag.Bool("insecure", true, "跳过服务端证书校验（测试用）")
	caFile := flag.String("ca", "", "CA 文件（-insecure=false 时使用）")
	certFile := flag.String("cert", "", "客户端证书（mTLS）")
	keyFile := flag.String("key", "", "客户端私钥（mTLS）")
	timeout := flag.Duration("timeout", 10*time.Second, "总超时")
	waitDownlink := flag.Duration("wait-downlink", 0, "发送 DataSmall 后等待控制面任务下发的时长")
	flag.Parse()

	dialer := &net.Dialer{Timeout: *timeout}
	var conn net.Conn
	var err error
	if *useTLS {
		cfg := &tls.Config{InsecureSkipVerify: *insecure, MinVersion: tls.VersionTLS12}
		if *caFile != "" {
			caData, readErr := os.ReadFile(*caFile)
			if readErr != nil {
				fail("read CA: %v", readErr)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caData) {
				fail("parse CA file")
			}
			cfg.RootCAs = pool
		}
		if *certFile != "" && *keyFile != "" {
			cert, loadErr := tls.LoadX509KeyPair(*certFile, *keyFile)
			if loadErr != nil {
				fail("load client cert: %v", loadErr)
			}
			cfg.Certificates = []tls.Certificate{cert}
		}
		conn, err = tls.DialWithDialer(dialer, "tcp", *addr, cfg)
	} else {
		conn, err = dialer.Dial("tcp", *addr)
	}
	if err != nil {
		fail("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(*timeout))

	register := encodeRegisterRequest(*uuid, *ip, *mac)
	if err := protocol.Encode(conn, &protocol.Frame{
		Type: protocol.TypeRegister, Version: protocol.ProtocolVersion, SeqID: 1, Payload: register,
	}); err != nil {
		fail("write register: %v", err)
	}
	resp, err := protocol.Decode(conn)
	if err != nil {
		fail("read register response: %v", err)
	}
	if resp.Type != protocol.TypeRegisterResp {
		fail("register response type = %s", resp.Type)
	}
	success, agentID, message := decodeRegisterResponse(resp.Payload)
	if !success || agentID == 0 {
		fail("register rejected: agent_id=%d message=%s", agentID, message)
	}
	fmt.Printf("REGISTER OK agent_id=%d\n", agentID)

	if err := protocol.Encode(conn, &protocol.Frame{
		Type: protocol.TypeHeartbeat, Version: protocol.ProtocolVersion, SeqID: 2,
		Payload: encodeHeartbeatRequest(agentID, "legacy-probe/1.0"),
	}); err != nil {
		fail("write heartbeat: %v", err)
	}
	resp, err = protocol.Decode(conn)
	if err != nil {
		fail("read heartbeat response: %v", err)
	}
	if resp.Type != protocol.TypeHeartbeat && resp.Type != protocol.TypeError {
		fail("heartbeat response type = %s", resp.Type)
	}
	fmt.Printf("HEARTBEAT OK agent_id=%d frame=%s\n", agentID, resp.Type)

	// 旧 agent 的 DataSmall 指标上报：验证 TCP 数据面到新指标存储的桥接。
	dataSmall := encodeDataSmall(*uuid, *ip, "cpu_usage", 42.5)
	if err := protocol.Encode(conn, &protocol.Frame{
		Type: protocol.TypeDataSmall, Version: protocol.ProtocolVersion, SeqID: 3, Payload: dataSmall,
	}); err != nil {
		fail("write data small: %v", err)
	}
	resp, err = protocol.Decode(conn)
	if err != nil {
		fail("read data small response: %v", err)
	}
	if resp.Type != protocol.TypeDataSmallResp {
		fail("data small response type = %s", resp.Type)
	}
	fmt.Printf("DATA_SMALL OK agent_id=%d frame=%s\n", agentID, resp.Type)

	if *waitDownlink > 0 {
		deadline := time.Now().Add(*waitDownlink)
		_ = conn.SetReadDeadline(deadline)
		for {
			frame, err := protocol.Decode(conn)
			if err != nil {
				fmt.Printf("DOWNLINK TIMEOUT after %s\n", *waitDownlink)
				return
			}
			if frame.Type == protocol.TypeCmdRestart {
				taskID := decodeFieldString(frame.Payload, 1)
				if taskID == "" {
					fail("restart task missing target id")
				}
				var ack []byte
				ack = protowire.AppendTag(ack, 1, protowire.BytesType)
				ack = protowire.AppendString(ack, taskID)
				ack = protowire.AppendTag(ack, 2, protowire.VarintType)
				ack = protowire.AppendVarint(ack, 1)
				ack = protowire.AppendTag(ack, 4, protowire.BytesType)
				ack = protowire.AppendString(ack, "legacy probe restart ok")
				if err := protocol.Encode(conn, &protocol.Frame{
					Type: protocol.TypeCmdAck, Version: protocol.ProtocolVersion, SeqID: 4, Payload: ack,
				}); err != nil {
					fail("write cmd ack: %v", err)
				}
				fmt.Printf("TASK_ACK OK target_id=%s action=restart\n", taskID)
				return
			}
			fmt.Printf("DOWNLINK frame=%s (ignored)\n", frame.Type)
		}
	}
}

func decodeFieldString(payload []byte, field protowire.Number) string {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return ""
		}
		payload = payload[n:]
		if number == field && wireType == protowire.BytesType {
			value, m := protowire.ConsumeString(payload)
			if m < 0 {
				return ""
			}
			return value
		}
		m := protowire.ConsumeFieldValue(number, wireType, payload)
		if m < 0 {
			return ""
		}
		payload = payload[m:]
	}
	return ""
}

func encodeDataSmall(uuid, ip, metric string, value float64) []byte {
	var metricPayload []byte
	metricPayload = protowire.AppendTag(metricPayload, 1, protowire.BytesType)
	metricPayload = protowire.AppendString(metricPayload, metric)
	metricPayload = protowire.AppendTag(metricPayload, 8, protowire.Fixed64Type)
	metricPayload = protowire.AppendFixed64(metricPayload, math.Float64bits(value))
	var tagEntry []byte
	tagEntry = protowire.AppendTag(tagEntry, 1, protowire.BytesType)
	tagEntry = protowire.AppendString(tagEntry, "host")
	tagEntry = protowire.AppendTag(tagEntry, 2, protowire.BytesType)
	tagEntry = protowire.AppendString(tagEntry, "legacy-probe")
	metricPayload = protowire.AppendTag(metricPayload, 12, protowire.BytesType)
	metricPayload = protowire.AppendBytes(metricPayload, tagEntry)

	var group []byte
	group = protowire.AppendTag(group, 1, protowire.BytesType)
	group = protowire.AppendString(group, "cpu")
	group = protowire.AppendTag(group, 10, protowire.BytesType)
	group = protowire.AppendBytes(group, metricPayload)

	var metricsData []byte
	metricsData = protowire.AppendTag(metricsData, 10, protowire.BytesType)
	metricsData = protowire.AppendBytes(metricsData, group)

	var out []byte
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	out = protowire.AppendString(out, uuid)
	out = protowire.AppendTag(out, 2, protowire.BytesType)
	out = protowire.AppendString(out, ip)
	out = protowire.AppendTag(out, 3, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(time.Now().Unix()))
	out = protowire.AppendTag(out, 5, protowire.BytesType)
	out = protowire.AppendBytes(out, metricsData)
	return out
}

func encodeRegisterRequest(uuid, ip, mac string) []byte {
	var info []byte
	info = protowire.AppendTag(info, 1, protowire.BytesType)
	info = protowire.AppendString(info, uuid)
	info = protowire.AppendTag(info, 2, protowire.BytesType)
	info = protowire.AppendString(info, ip)
	info = protowire.AppendTag(info, 3, protowire.BytesType)
	info = protowire.AppendString(info, mac)
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	out = protowire.AppendBytes(out, info)
	return out
}

func encodeHeartbeatRequest(agentID uint64, version string) []byte {
	var identity []byte
	identity = protowire.AppendTag(identity, 1, protowire.VarintType)
	identity = protowire.AppendVarint(identity, agentID)
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	out = protowire.AppendBytes(out, identity)
	out = protowire.AppendTag(out, 2, protowire.BytesType)
	out = protowire.AppendString(out, version)
	return out
}

func decodeRegisterResponse(payload []byte) (bool, uint64, string) {
	var success bool
	var agentID uint64
	var message string
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			break
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return false, 0, "malformed response"
			}
			success = value == 1
			payload = payload[m:]
		case number == 2 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return false, 0, "malformed response"
			}
			agentID = value
			payload = payload[m:]
		case number == 6 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeString(payload)
			if m < 0 {
				return false, 0, "malformed response"
			}
			message = value
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return false, 0, "malformed response"
			}
			payload = payload[m:]
		}
	}
	return success, agentID, message
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "legacy-tcp-probe: "+format+"\n", args...)
	os.Exit(1)
}
