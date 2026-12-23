package planjson

import (
	"strings"
	"testing"
)

func TestUnambiguousPlans(t *testing.T) {
	var p struct {
		ID int64 `json:"id"`
	}
	if err := Decode(strings.NewReader(`{"id":9223372036854775807}`), &p); err != nil || p.ID != 1<<63-1 {
		t.Fatal(err)
	}
	for _, s := range []string{"", "null", "[]", `{"id":null}`, `{"id":1,"id":2}`, `{"id":1,"ID":2}`,
		`{"ID":2}`, `{"id":"2"}`, `{"x":3}`, `{"id":2}{"id":3}`, `{"id":3`,
		`{"id":` + strings.Repeat("[", 20) + strings.Repeat("]", 20) + "}", strings.Repeat(" ", maxPlan) + "{}"} {
		if Decode(strings.NewReader(s), &p) == nil {
			t.Fatalf("accepted invalid document (%d bytes)", len(s))
		}
	}
}
