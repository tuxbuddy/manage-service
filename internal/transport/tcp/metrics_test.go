package tcp

import (
	"math"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestDecodeLegacyMetricsMessage(t *testing.T) {
	metric := appendString(nil, 1, "cpu_usage")
	metric = protowire.AppendTag(metric, 8, protowire.Fixed64Type)
	metric = protowire.AppendFixed64(metric, math.Float64bits(12.5))
	group := protowire.AppendTag(nil, 10, protowire.BytesType)
	group = protowire.AppendBytes(group, metric)
	data := protowire.AppendTag(nil, 10, protowire.BytesType)
	data = protowire.AppendBytes(data, group)
	payload := appendString(nil, 1, "uuid-1")
	payload = protowire.AppendTag(payload, 5, protowire.BytesType)
	payload = protowire.AppendBytes(payload, data)

	uuid, _, samples := decodeMetricsMessage(payload)
	if uuid != "uuid-1" || len(samples) != 1 || samples[0].Metric != "cpu_usage" || samples[0].Value != 12.5 {
		t.Fatalf("decoded uuid=%q samples=%+v", uuid, samples)
	}
}
