package verify

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// The comparison must follow the requested direction even for signed gauges.
// In particular both of the first examples used to be reported as +70%.
func TestImprovementFollowsDirection(t *testing.T) {
	cases := []struct {
		direction               string
		before, after, expected float64
		verdict                 string
	}{
		{"increase", -10, -17, -70, VerdictFailed},
		{"decrease", -10, -3, -70, VerdictFailed},
		{"increase", -10, -3, 70, VerdictSucceeded},
		{"decrease", -10, -17, 70, VerdictSucceeded},
		{"increase", -10, 0, 100, VerdictSucceeded},
		{"decrease", 10, -10, 200, VerdictSucceeded},
		{"increase", -math.MaxFloat64, math.MaxFloat64, 200, VerdictSucceeded},
		{"increase", 0, 1, 0, VerdictInconclusive},
		{"increase", math.SmallestNonzeroFloat64, 10, 0, VerdictInconclusive},
		{"decrease", .002, .001, 50, VerdictSucceeded},
		{"increase", 3.125, 3.75, 20, VerdictSucceeded},
		{"decrease", 100, 80.01, 19.99, VerdictFailed},
	}
	key := "metric:signed:margin:avg"
	for _, tt := range cases {
		th := []Threshold{{Selector: key, Direction: tt.direction, MinPct: 20}}
		e := Evaluate("sample", time.Now(), th, map[string]Summary{key: {Count: 1, Avg: tt.before}}, map[string]Summary{key: {Count: 1, Avg: tt.after}})
		if e.Verdict != tt.verdict || len(e.Metrics) != 1 || math.Abs(e.Metrics[0].DeltaPct-tt.expected) > 1e-8 {
			t.Errorf("%s %v -> %v: verdict=%s, evidence=%+v", tt.direction, tt.before, tt.after, e.Verdict, e.Metrics)
		}
		if _, err := json.Marshal(e); err != nil {
			t.Errorf("unreadable receipt: %v", err)
		}
	}
}

func TestLargeGaugeMeanAndEmptyCriteria(t *testing.T) {
	values := []float64{math.MaxFloat64, math.MaxFloat64}
	if a := summarize(values); a.Avg != math.MaxFloat64 || marshalJSON(a) == "" {
		t.Errorf("finite observations lost: %+v", a)
	}
	if ev := Evaluate("empty", time.Now(), nil, nil, nil); ev.Verdict != VerdictInconclusive {
		t.Errorf("no comparison cannot establish improvement: %s", ev.Verdict)
	}
	if (Threshold{Selector: "metric:signed:avg", Direction: "increase", MinPct: math.NaN()}).Validate() == nil {
		t.Error("threshold must be finite")
	}
}
