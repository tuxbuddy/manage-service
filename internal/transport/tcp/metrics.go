package tcp

import (
	"context"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"gitee.com/OpenCloudOS/ocmanager/tms/pkg/protocol"
	metricsvc "github.com/yi-nology/manage-service/internal/app/metric"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
)

// handleDataSmall 解析旧 agent 的 MetricsMessage 并写入新指标存储。
// 解析失败也回 ACK，避免旧 agent 因数据格式差异反复重发。
func (b *bridge) handleDataSmall(ctx context.Context, conn net.Conn, frame *protocol.Frame, agentID uint64) {
	uuid, ip, samples := decodeMetricsMessage(frame.Payload)
	if agentID == 0 {
		if uuid != "" {
			if agent, err := dao.NewAgentRepository().GetByUUID(ctx, uuid); err == nil {
				agentID = agent.ID
			}
		}
		if agentID == 0 && ip != "" {
			if agent, err := dao.NewAgentRepository().GetByIP(ctx, ip); err == nil {
				agentID = agent.ID
			}
		}
	}
	if agentID != 0 && len(samples) > 0 {
		if err := metricsvc.NewService().Ingest(ctx, agentID, samples); err != nil {
			b.log.Warn("legacy metrics ingest failed", "agent_id", agentID, "error", err)
		}
	}
	_ = writeFrame(conn, frame.SeqID, protocol.TypeDataSmallResp, nil)
}

func decodeMetricsMessage(payload []byte) (uuid, ip string, samples []metricsvc.Sample) {
	uuid = fieldString(payload, 1)
	ip = fieldString(payload, 2)
	serverTS := int64(fieldVarint(payload, 3))
	for _, field := range repeatedBytes(payload, 5) {
		samples = append(samples, decodeMetricsData(field, serverTS)...)
	}
	if len(samples) > 5000 {
		samples = samples[:5000]
	}
	return
}

func decodeMetricsData(payload []byte, serverTS int64) []metricsvc.Sample {
	dataTS := int64(fieldFixed64(payload, 1))
	if dataTS == 0 {
		dataTS = serverTS * int64(time.Second)
	}
	var out []metricsvc.Sample
	for _, group := range repeatedBytes(payload, 10) {
		groupName := fieldString(group, 1)
		for _, metric := range repeatedBytes(group, 10) {
			if sample, ok := decodeMetric(metric, groupName, dataTS); ok {
				out = append(out, sample)
			}
		}
		for _, metric := range repeatedBytes(group, 11) {
			if sample, ok := decodeMetricID(metric, groupName, dataTS); ok {
				out = append(out, sample)
			}
		}
	}
	return out
}

func decodeMetric(payload []byte, groupName string, fallbackTS int64) (metricsvc.Sample, bool) {
	name := fieldString(payload, 1)
	ts := int64(fieldFixed64(payload, 2))
	value, ok := metricValue(payload)
	if !ok {
		return metricsvc.Sample{}, false
	}
	if name == "" {
		name = groupName
	}
	if name == "" {
		return metricsvc.Sample{}, false
	}
	if ts == 0 {
		ts = fallbackTS
	}
	return metricsvc.Sample{Metric: name, Value: value, Tags: metricTags(payload), TS: toUnixSeconds(ts)}, true
}

func decodeMetricID(payload []byte, groupName string, fallbackTS int64) (metricsvc.Sample, bool) {
	id := fieldVarint(payload, 1)
	ts := int64(fieldFixed64(payload, 2))
	value, ok := metricValue(payload)
	if !ok {
		return metricsvc.Sample{}, false
	}
	name := groupName
	if name != "" {
		name += "." + strconv.FormatUint(id, 10)
	} else {
		name = "metric_" + strconv.FormatUint(id, 10)
	}
	if ts == 0 {
		ts = fallbackTS
	}
	return metricsvc.Sample{Metric: name, Value: value, Tags: metricTags(payload), TS: toUnixSeconds(ts)}, true
}

func metricValue(payload []byte) (float64, bool) {
	if value, ok := fieldFixed32Float(payload, 7); ok {
		return float64(value), true
	}
	if value, ok := fieldFixed64Double(payload, 8); ok {
		return value, true
	}
	if raw, err := firstBytes(payload, 10); err == nil { // NumValue { double value = 1; }
		if value, ok := fieldFixed64Double(raw, 1); ok {
			return value, true
		}
	}
	if raw, err := firstBytes(payload, 11); err == nil { // StrValue fallback
		if value := fieldString(raw, 1); value != "" {
			if parsed, err := strconv.ParseFloat(value, 64); err == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}

func metricTags(payload []byte) map[string]string {
	tags := map[string]string{}
	// Metric.tags: map<string,string>，entry = {key=1 string, value=2 string}
	for _, entry := range repeatedBytes(payload, 12) {
		key := fieldString(entry, 1)
		value := fieldString(entry, 2)
		if key != "" {
			tags[key] = value
		}
	}
	return tags
}

func toUnixSeconds(ns int64) int64 {
	if ns <= 0 {
		return time.Now().Unix()
	}
	if ns > 1_000_000_000_000_000 {
		return ns / int64(time.Second)
	}
	return ns
}

// repeatedBytes 返回某字段所有 bytes 值。
func repeatedBytes(payload []byte, field protowire.Number) [][]byte {
	var out [][]byte
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return out
		}
		payload = payload[n:]
		switch wireType {
		case protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return out
			}
			if number == field {
				out = append(out, value)
			}
			payload = payload[m:]
		case protowire.VarintType:
			_, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return out
			}
			payload = payload[m:]
		case protowire.Fixed64Type:
			_, m := protowire.ConsumeFixed64(payload)
			if m < 0 {
				return out
			}
			payload = payload[m:]
		case protowire.Fixed32Type:
			_, m := protowire.ConsumeFixed32(payload)
			if m < 0 {
				return out
			}
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return out
			}
			payload = payload[m:]
		}
	}
	return out
}

func fieldFixed64(payload []byte, field protowire.Number) uint64 {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return 0
		}
		payload = payload[n:]
		if wireType == protowire.Fixed64Type {
			value, m := protowire.ConsumeFixed64(payload)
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

func fieldFixed64Double(payload []byte, field protowire.Number) (float64, bool) {
	bits := fieldFixed64(payload, field)
	if bits == 0 {
		return 0, false
	}
	return math.Float64frombits(bits), true
}

func fieldFixed32Float(payload []byte, field protowire.Number) (float32, bool) {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return 0, false
		}
		payload = payload[n:]
		if wireType == protowire.Fixed32Type {
			value, m := protowire.ConsumeFixed32(payload)
			if m < 0 {
				return 0, false
			}
			if number == field {
				return math.Float32frombits(value), true
			}
			payload = payload[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(number, wireType, payload)
		if m < 0 {
			return 0, false
		}
		payload = payload[m:]
	}
	return 0, false
}

func metricNameKey(group string, name string) string {
	return strings.TrimSpace(group + "." + name)
}
