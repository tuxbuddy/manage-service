package cronx

import (
	"testing"
	"time"
)

func TestParseAndNext(t *testing.T) {
	s, err := Parse("*/15 2 * * *")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	base := time.Date(2026, 12, 27, 1, 50, 0, 0, time.UTC)
	if got, want := s.Next(base), time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
	if got, want := s.Next(time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)), time.Date(2026, 12, 27, 2, 15, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
}

func TestWeekdayAndDaySemantics(t *testing.T) {
	s, err := Parse("0 3 * * 1") // 每周一 03:00
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// 2026-12-27 是周日。
	got := s.Next(time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC))
	if got.Weekday() != time.Monday || got.Hour() != 3 || got.Minute() != 0 {
		t.Fatalf("unexpected next: %v", got)
	}
	if _, err := Parse("bad"); err == nil {
		t.Fatal("expected parse error")
	}
	if _, err := Parse("61 * * * *"); err == nil {
		t.Fatal("expected range error")
	}
}

func TestNextFractionalOffset(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := Parse("0 9 * * *")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 31, 8, 58, 0, 0, loc)
	if got := spec.Next(start); !got.Equal(start.Add(2 * time.Minute)) {
		t.Fatalf("local 09:00 skipped: %v", got)
	}
}
