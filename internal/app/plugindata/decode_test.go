package plugindata

import (
	"bytes"
	"compress/zlib"
	"math"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func appendBytesField(out []byte, number protowire.Number, value []byte) []byte {
	out = protowire.AppendTag(out, number, protowire.BytesType)
	return protowire.AppendBytes(out, value)
}

func appendStringField(out []byte, number protowire.Number, value string) []byte {
	out = protowire.AppendTag(out, number, protowire.BytesType)
	return protowire.AppendString(out, value)
}

func appendVarintField(out []byte, number protowire.Number, value uint64) []byte {
	out = protowire.AppendTag(out, number, protowire.VarintType)
	return protowire.AppendVarint(out, value)
}

func appendDoubleField(out []byte, number protowire.Number, value float64) []byte {
	out = protowire.AppendTag(out, number, protowire.Fixed64Type)
	return protowire.AppendFixed64(out, math.Float64bits(value))
}

func appendMapEntry(key, value string) []byte {
	var entry []byte
	entry = appendStringField(entry, 1, key)
	entry = appendStringField(entry, 2, value)
	return entry
}

func TestDecodePluginDataCompressedAndStringMetrics(t *testing.T) {
	moduleMetric := []byte{}
	moduleMetric = appendStringField(moduleMetric, 1, "module")
	moduleMetric = appendStringField(moduleMetric, 9, "ext4")
	moduleMetric = appendBytesField(moduleMetric, 12, appendMapEntry("status", "Live"))

	group := []byte{}
	group = appendStringField(group, 1, "modules")
	group = appendBytesField(group, 10, moduleMetric)

	sysArgMetric := []byte{}
	sysArgMetric = appendStringField(sysArgMetric, 1, "system_arg")
	sysArgMetric = appendStringField(sysArgMetric, 9, "net.ipv4.ip_forward")
	sysArgMetric = appendBytesField(sysArgMetric, 12, appendMapEntry("val", "1"))
	sysGroup := []byte{}
	sysGroup = appendStringField(sysGroup, 1, "system_args")
	sysGroup = appendBytesField(sysGroup, 10, sysArgMetric)

	cpuMetric := []byte{}
	cpuMetric = appendStringField(cpuMetric, 1, "cpu_cores")
	cpuMetric = appendDoubleField(cpuMetric, 8, 8)
	cpuGroup := []byte{}
	cpuGroup = appendStringField(cpuGroup, 1, "cpu")
	cpuGroup = appendBytesField(cpuGroup, 10, cpuMetric)

	metricsData := []byte{}
	metricsData = protowire.AppendTag(metricsData, 1, protowire.Fixed64Type)
	metricsData = protowire.AppendFixed64(metricsData, uint64(1700000000000000000))
	for _, item := range [][]byte{group, sysGroup, cpuGroup} {
		metricsData = appendBytesField(metricsData, 10, item)
	}

	plugin := []byte{}
	plugin = appendStringField(plugin, 1, "sysinfo_collector")
	plugin = appendStringField(plugin, 2, "v1")
	plugin = appendVarintField(plugin, 10, 1)
	plugin = appendBytesField(plugin, 11, metricsData)

	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	if _, err := writer.Write(plugin); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	for name, raw := range map[string][]byte{"compressed": compressed.Bytes(), "raw": plugin} {
		t.Run(name, func(t *testing.T) {
			payload, err := Decode(raw)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if payload.Plugin != "sysinfo_collector" || payload.Version != "v1" {
				t.Fatalf("header = %+v", payload)
			}
			if len(payload.Metrics) != 3 {
				t.Fatalf("metrics = %+v", payload.Metrics)
			}
			if payload.Metrics[0].Group != "modules" || payload.Metrics[0].Str != "ext4" ||
				payload.Metrics[0].Tags["status"] != "Live" {
				t.Fatalf("module metric = %+v", payload.Metrics[0])
			}
			if payload.Metrics[1].Str != "net.ipv4.ip_forward" || payload.Metrics[1].Tags["val"] != "1" {
				t.Fatalf("system arg = %+v", payload.Metrics[1])
			}
			if payload.Metrics[2].Num == nil || *payload.Metrics[2].Num != 8 {
				t.Fatalf("cpu metric = %+v", payload.Metrics[2])
			}
			if payload.Metrics[0].TS.Unix() != 1700000000 {
				t.Fatalf("ts = %v", payload.Metrics[0].TS)
			}
		})
	}
}

func TestDecodeMetricID(t *testing.T) {
	metricID := []byte{}
	metricID = appendVarintField(metricID, 1, 3)
	metricID = appendDoubleField(metricID, 8, 42.5)
	group := []byte{}
	group = appendStringField(group, 1, "cpu")
	group = appendBytesField(group, 11, metricID)
	metricsData := appendBytesField(nil, 10, group)
	plugin := []byte{}
	plugin = appendStringField(plugin, 1, "os_monitor")
	plugin = appendBytesField(plugin, 11, metricsData)

	payload, err := Decode(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Metrics) != 1 || payload.Metrics[0].Name != "cpu.3" ||
		payload.Metrics[0].Num == nil || *payload.Metrics[0].Num != 42.5 {
		t.Fatalf("metrics = %+v", payload.Metrics)
	}
}
