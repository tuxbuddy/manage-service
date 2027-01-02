package vuln

import "testing"

func TestDPKGVersionCmp(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0},
		{"1.0~rc1", "1.0", -1},
		{"1.0", "1.0~rc1", 1},
		{"1:1.0", "2.0", 1},
		{"2.0", "1:1.0", -1},
		{"1.0-2", "1.0-1", 1},
		{"1.0-1", "1.0-1ubuntu1", -1},
		{"3.0.2", "3.0.2-0ubuntu1", -1},
		{"3.0.2", "3.0.1-0ubuntu1", 1},
		{"1.2.3", "1.2.10", -1},
		{"1.02", "1.2", 0},
	}
	for _, tc := range cases {
		if got := DPKGVersionCmp(tc.a, tc.b); got != tc.want {
			t.Fatalf("DPKGVersionCmp(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
