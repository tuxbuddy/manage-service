package tcp

import (
	"errors"

	"google.golang.org/protobuf/encoding/protowire"
)

// 这几个旧协议消息只需要字段级编解码；直接使用 protowire，避免把旧
// tms/proto 模块的 trpc-go 运行时依赖带进 manage-service。

func decodeRegisterRequest(payload []byte) (uuid, ip, mac string, err error) {
	// RegisterRequest { AgentInfo info = 1; }
	info, err := firstBytes(payload, 1)
	if err != nil {
		return "", "", "", err
	}
	uuid = fieldString(info, 1)
	ip = fieldString(info, 2)
	mac = fieldString(info, 3)
	return
}

func decodeHeartbeatRequest(payload []byte) (agentID uint64, agentVersion string) {
	agentID = fieldVarint(payload, 1) // 兼容 heartbeat 早期把 agent_id 放在顶层
	if identity, err := firstBytes(payload, 1); err == nil {
		agentID = fieldVarint(identity, 1)
	}
	agentVersion = fieldString(payload, 2)
	return
}

// decodeHeartbeatSystemInfo 提取心跳帧的 system_info 字段（HeartbeatRequest
// field 5，不透明 JSON 载荷）。新 agent 在其中携带 #42/#43 观测块
// （persistence_stats / edge，与 HTTP 心跳体同形）；老 agent 没有该字段或
// 装的是别的 JSON——缺失/解析失败都按「本次心跳无块」处理，不影响心跳。
func decodeHeartbeatSystemInfo(payload []byte) []byte {
	raw, err := firstBytes(payload, 5)
	if err != nil {
		return nil
	}
	return raw
}

func decodeRenewRequest(payload []byte) uint64 {
	return fieldVarint(payload, 1)
}

func encodeRegisterResponse(success bool, agentID uint64, certPEM, keyPEM, caPEM []byte, errMsg string) []byte {
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.VarintType)
	if success {
		out = protowire.AppendVarint(out, 1)
	} else {
		out = protowire.AppendVarint(out, 0)
	}
	if agentID > 0 {
		out = protowire.AppendTag(out, 2, protowire.VarintType)
		out = protowire.AppendVarint(out, agentID)
	}
	out = appendBytes(out, 3, certPEM)
	out = appendBytes(out, 4, keyPEM)
	out = appendBytes(out, 5, caPEM)
	if errMsg != "" {
		out = appendString(out, 6, errMsg)
	}
	return out
}

func encodeRenewResponse(success bool, certPEM, keyPEM []byte, errMsg string) []byte {
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.VarintType)
	if success {
		out = protowire.AppendVarint(out, 1)
	}
	out = appendBytes(out, 2, certPEM)
	out = appendBytes(out, 3, keyPEM)
	if errMsg != "" {
		out = appendString(out, 4, errMsg)
	}
	return out
}

func encodeHeartbeatResponse(success bool) []byte {
	out := protowire.AppendTag(nil, 1, protowire.VarintType)
	if success {
		return protowire.AppendVarint(out, 1)
	}
	return protowire.AppendVarint(out, 0)
}

func firstBytes(payload []byte, field protowire.Number) ([]byte, error) {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return nil, errors.New("invalid protobuf tag")
		}
		payload = payload[n:]
		switch wireType {
		case protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return nil, errors.New("invalid protobuf bytes")
			}
			if number == field {
				return value, nil
			}
			payload = payload[m:]
		case protowire.VarintType:
			_, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return nil, errors.New("invalid protobuf varint")
			}
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return nil, errors.New("invalid protobuf field")
			}
			payload = payload[m:]
		}
	}
	return nil, errors.New("field not found")
}

func fieldString(payload []byte, field protowire.Number) string {
	if raw, err := firstBytes(payload, field); err == nil {
		return string(raw)
	}
	return ""
}

func fieldVarint(payload []byte, field protowire.Number) uint64 {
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

func appendBytes(out []byte, field protowire.Number, value []byte) []byte {
	if len(value) == 0 {
		return out
	}
	out = protowire.AppendTag(out, field, protowire.BytesType)
	return protowire.AppendBytes(out, value)
}

func appendString(out []byte, field protowire.Number, value string) []byte {
	out = protowire.AppendTag(out, field, protowire.BytesType)
	return protowire.AppendString(out, value)
}
