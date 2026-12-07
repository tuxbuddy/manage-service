// Package plugindata 解码旧 ocm-agent 插件上报的 PluginData / MetricsData。
//
// 旧链路：
//
//	插件 --Unix socket--> agent --DATA_SMALL/DATA_LARGE--> gateway --> msg-etl
//
// 插件 SDK 先把 PluginData 做 zlib 压缩再写 socket；新控制面直接复用同一份
// 字节流，因此这里先尝试解压，再按 protobuf 字段号解码，避免引入旧
// trpc-go 运行时依赖。
package plugindata

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// Metric 是解码后的一条旧插件指标。Num 与 Str 最多有一个非空；
// 两者都为空表示该条指标没有采集到值（旧 agent 用 tags["error"] 表达错误）。
type Metric struct {
	Group string
	Name  string
	Num   *float64
	Str   string
	Tags  map[string]string
	TS    time.Time
}

// Payload 是一次插件上报的完整解码结果。
type Payload struct {
	Plugin     string
	Version    string
	Attr       map[string]string
	DataType   int
	Compressed bool
	Metrics    []Metric
}

// Decode 解码插件上报。兼容旧的“压缩 PluginData”和未压缩 PluginData。
func Decode(raw []byte) (*Payload, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty plugin payload")
	}
	body := raw
	compressed := false
	if reader, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
		if data, readErr := io.ReadAll(reader); readErr == nil {
			body = data
			compressed = true
		}
		_ = reader.Close()
	}
	if len(body) == 0 {
		return nil, errors.New("plugin payload decompressed to empty")
	}
	out := &Payload{Attr: map[string]string{}, Compressed: compressed, DataType: 1}
	if err := decodePluginData(body, out); err != nil {
		return nil, err
	}
	if out.Plugin == "" {
		return nil, errors.New("plugin name is empty")
	}
	return out, nil
}

func decodePluginData(payload []byte, out *Payload) error {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return errors.New("invalid plugin tag")
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return errors.New("invalid plugin name")
			}
			out.Plugin = string(value)
			payload = payload[m:]
		case number == 2 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return errors.New("invalid plugin version")
			}
			out.Version = string(value)
			payload = payload[m:]
		case number == 4 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return errors.New("invalid plugin attr")
			}
			key, val := decodeMapEntry(value)
			if key != "" {
				out.Attr[key] = val
			}
			payload = payload[m:]
		case number == 10 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return errors.New("invalid data type")
			}
			out.DataType = int(value)
			payload = payload[m:]
		case number == 11 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return errors.New("invalid plugin data")
			}
			out.Metrics = append(out.Metrics, decodeMetricsData(value)...)
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return errors.New("invalid plugin field")
			}
			payload = payload[m:]
		}
	}
	return nil
}

func decodeMetricsData(payload []byte) []Metric {
	var dataTS time.Time
	groups := make([][]byte, 0, 4)
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return nil
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.Fixed64Type:
			value, m := protowire.ConsumeFixed64(payload)
			if m < 0 {
				return nil
			}
			if value > 0 {
				dataTS = time.Unix(0, int64(value)).UTC()
			}
			payload = payload[m:]
		case number == 10 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return nil
			}
			groups = append(groups, value)
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return nil
			}
			payload = payload[m:]
		}
	}
	out := make([]Metric, 0, 32)
	for _, group := range groups {
		out = append(out, decodeMetricGroup(group, dataTS)...)
	}
	return out
}

func decodeMetricGroup(payload []byte, fallback time.Time) []Metric {
	name := ""
	metrics := make([][]byte, 0, 8)
	metricIDs := make([][]byte, 0, 8)
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return nil
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return nil
			}
			name = string(value)
			payload = payload[m:]
		case number == 10 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return nil
			}
			metrics = append(metrics, value)
			payload = payload[m:]
		case number == 11 && wireType == protowire.BytesType:
			value, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return nil
			}
			metricIDs = append(metricIDs, value)
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return nil
			}
			payload = payload[m:]
		}
	}
	out := make([]Metric, 0, len(metrics)+len(metricIDs))
	for _, raw := range metrics {
		if metric, ok := decodeMetric(raw, name, fallback); ok {
			out = append(out, metric)
		}
	}
	for _, raw := range metricIDs {
		if metric, ok := decodeMetricID(raw, name, fallback); ok {
			out = append(out, metric)
		}
	}
	return out
}

func decodeMetric(payload []byte, group string, fallback time.Time) (Metric, bool) {
	metric := Metric{Group: group, Tags: map[string]string{}, TS: fallback}
	ts := int64(0)
	var value float64
	hasNum := false
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return Metric{}, false
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			metric.Name = string(raw)
			payload = payload[m:]
		case number == 2 && wireType == protowire.Fixed64Type:
			raw, m := protowire.ConsumeFixed64(payload)
			if m < 0 {
				return Metric{}, false
			}
			ts = int64(raw)
			payload = payload[m:]
		case number == 7 && wireType == protowire.Fixed32Type:
			raw, m := protowire.ConsumeFixed32(payload)
			if m < 0 {
				return Metric{}, false
			}
			value = float64(math.Float32frombits(raw))
			hasNum = true
			payload = payload[m:]
		case number == 8 && wireType == protowire.Fixed64Type:
			raw, m := protowire.ConsumeFixed64(payload)
			if m < 0 {
				return Metric{}, false
			}
			value = math.Float64frombits(raw)
			hasNum = true
			payload = payload[m:]
		case number == 9 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			metric.Str = string(raw)
			payload = payload[m:]
		case number == 10 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			if nested, ok := decodeDoubleField(raw, 1); ok {
				value = nested
				hasNum = true
			}
			payload = payload[m:]
		case number == 11 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			if nested := fieldBytes(raw, 1); nested != nil {
				metric.Str = string(nested)
			}
			payload = payload[m:]
		case number == 12 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			key, val := decodeMapEntry(raw)
			if key != "" {
				metric.Tags[key] = val
			}
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return Metric{}, false
			}
			payload = payload[m:]
		}
	}
	if metric.Name == "" {
		metric.Name = group
	}
	if metric.Name == "" {
		return Metric{}, false
	}
	if ts > 0 {
		metric.TS = time.Unix(0, ts).UTC()
	}
	if hasNum {
		metric.Num = &value
		return metric, true
	}
	// 旧 sysinfo 插件大量使用 str_value。若值本身是数字，仍进入数值指标，
	// 否则作为字符串型插件数据保存。
	if metric.Str == "" {
		return Metric{}, false
	}
	if parsed, err := parseFloat(metric.Str); err == nil {
		metric.Num = &parsed
	}
	return metric, true
}

func decodeMetricID(payload []byte, group string, fallback time.Time) (Metric, bool) {
	id := uint64(0)
	ts := int64(0)
	var value float64
	hasNum := false
	str := ""
	tags := map[string]string{}
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return Metric{}, false
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.VarintType:
			raw, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return Metric{}, false
			}
			id = raw
			payload = payload[m:]
		case number == 2 && wireType == protowire.Fixed64Type:
			raw, m := protowire.ConsumeFixed64(payload)
			if m < 0 {
				return Metric{}, false
			}
			ts = int64(raw)
			payload = payload[m:]
		case number == 7 && wireType == protowire.Fixed32Type:
			raw, m := protowire.ConsumeFixed32(payload)
			if m < 0 {
				return Metric{}, false
			}
			value = float64(math.Float32frombits(raw))
			hasNum = true
			payload = payload[m:]
		case number == 8 && wireType == protowire.Fixed64Type:
			raw, m := protowire.ConsumeFixed64(payload)
			if m < 0 {
				return Metric{}, false
			}
			value = math.Float64frombits(raw)
			hasNum = true
			payload = payload[m:]
		case number == 9 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			str = string(raw)
			payload = payload[m:]
		case number == 10 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			if nested, ok := decodeDoubleField(raw, 1); ok {
				value = nested
				hasNum = true
			}
			payload = payload[m:]
		case number == 11 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			if nested := fieldBytes(raw, 1); nested != nil {
				str = string(nested)
			}
			payload = payload[m:]
		case number == 12 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return Metric{}, false
			}
			key, val := decodeMapEntry(raw)
			if key != "" {
				tags[key] = val
			}
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return Metric{}, false
			}
			payload = payload[m:]
		}
	}
	name := ""
	if group != "" {
		name = fmt.Sprintf("%s.%d", group, id)
	} else {
		name = fmt.Sprintf("metric_%d", id)
	}
	metric := Metric{Group: group, Name: name, Tags: tags, TS: fallback}
	if ts > 0 {
		metric.TS = time.Unix(0, ts).UTC()
	}
	if hasNum {
		metric.Num = &value
		return metric, true
	}
	if str == "" {
		return Metric{}, false
	}
	metric.Str = str
	if parsed, err := parseFloat(str); err == nil {
		metric.Num = &parsed
	}
	return metric, true
}

func decodeMapEntry(payload []byte) (string, string) {
	key := ""
	value := ""
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return key, value
		}
		payload = payload[n:]
		if wireType == protowire.BytesType {
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return key, value
			}
			if number == 1 {
				key = string(raw)
			} else if number == 2 {
				value = string(raw)
			}
			payload = payload[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(number, wireType, payload)
		if m < 0 {
			return key, value
		}
		payload = payload[m:]
	}
	return key, value
}

func decodeDoubleField(payload []byte, field protowire.Number) (float64, bool) {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return 0, false
		}
		payload = payload[n:]
		if number == field && wireType == protowire.Fixed64Type {
			raw, m := protowire.ConsumeFixed64(payload)
			if m < 0 {
				return 0, false
			}
			return math.Float64frombits(raw), true
		}
		m := protowire.ConsumeFieldValue(number, wireType, payload)
		if m < 0 {
			return 0, false
		}
		payload = payload[m:]
	}
	return 0, false
}

func fieldBytes(payload []byte, field protowire.Number) []byte {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return nil
		}
		payload = payload[n:]
		if number == field && wireType == protowire.BytesType {
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return nil
			}
			return raw
		}
		m := protowire.ConsumeFieldValue(number, wireType, payload)
		if m < 0 {
			return nil
		}
		payload = payload[m:]
	}
	return nil
}

func parseFloat(raw string) (float64, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, errors.New("empty")
	}
	return strconv.ParseFloat(value, 64)
}
