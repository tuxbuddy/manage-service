package plugindata

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
)

// Exercise the actual host's compressed PluginData, including the negative
// rows. Neither the reviewed metadata nor an offline ledger is a type handler.
func TestC06NativeBoundary(t *testing.T) {
	read := func(name, want string, out any) {
		t.Helper()
		b, err := os.ReadFile("../testdata/c06/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprintf("%x", sha256.Sum256(b)) != want {
			t.Fatalf("unexpected %s fixture", name)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
	}
	var samples struct {
		Deliveries []struct {
			ID       string `json:"event_id"`
			Node     string
			Received string `json:"received_at"`
			Event    json.RawMessage
		}
	}
	var frames []struct {
		ID       string `json:"event_id"`
		Node     string
		Received string `json:"received_at"`
		Payload  []byte `json:"plugin_data_zlib"`
	}
	read("samples", "9f3aacd4c1a9cea33629156edeb08e8b138d5c9c24f339f40a75485a41a5a7ed", &samples)
	read("frames", "5d5dc78e580df56a0f812e0dfd7ee18c9c2137e802089f8578ab9364306bcd25", &frames)
	if len(samples.Deliveries) != 12 || len(frames) != 12 {
		t.Fatal("incomplete batch")
	}
	for i, f := range frames {
		d := samples.Deliveries[i]
		if d.ID != f.ID || d.Node != f.Node || d.Received != f.Received {
			t.Fatalf("wrong envelope %d", i)
		}
		body, compressed, err := decompress(f.Payload)
		if err != nil || !compressed {
			t.Fatalf("bad compression at %d: %v", i, err)
		}
		p, err := parseShell(body)
		if err != nil || p.dataType != 46 || p.plugin != "security-sensor" || p.version != "v1.0.0" || len(p.dataEntries) != 1 {
			t.Fatalf("unexpected frame %d: %v", i, err)
		}
		var expected bytes.Buffer
		if err := json.Compact(&expected, d.Event); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(p.dataEntries[0], expected.Bytes()) {
			t.Fatalf("payload drift at %d", i)
		}
		var unsupported *UnsupportedDataTypeError
		if parsed, err := DecodeTyped(f.Payload); parsed != nil || !errors.As(err, &unsupported) || unsupported.DataType != 46 {
			t.Fatalf("review new security handler before changing this boundary: %v", err)
		}
	}
	t.Log("verified 12 host frames; native type 46 remains unsupported")
}
