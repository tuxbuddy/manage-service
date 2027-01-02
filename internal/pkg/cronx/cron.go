// Package cronx 提供最小可用的五段式 Cron 表达式解析与下次触发时间计算。
//
// 支持：分钟 时 日 月 周。每段支持 `*`、`*/n`、`a`、`a-b`、`a-b/n` 与逗号列表。
// 周字段 0–6（0=周日），7 视作 0。日/周同时被限定的时候按标准 cron 语义取
// 并集（匹配任一即可）；只有一个被限定时按该字段匹配。
// 不引入第三方依赖，够作业/补丁调度使用。
package cronx

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // minimal service images may omit the system zone database
)

// Schedule 编译后的调度表达式。
type Schedule struct {
	minute uint64 // 0-59
	hour   uint32 // 0-23
	dom    uint32 // 1-31
	month  uint16 // 1-12
	dow    uint8  // 0-6
	domAny bool
	dowAny bool
	spec   string
}

func parseField(field string, min, max int) (uint64, bool, error) {
	var mask uint64
	anyVal := field == "*"
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return 0, false, fmt.Errorf("empty cron field part in %q", field)
		}
		step := 1
		base := part
		if i := strings.Index(part, "/"); i >= 0 {
			base = part[:i]
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 || n > max-min+1 {
				return 0, false, fmt.Errorf("invalid cron step in %q", part)
			}
			step = n
		}
		lo, hi := min, max
		if base != "*" {
			if i := strings.Index(base, "-"); i >= 0 {
				a, e1 := strconv.Atoi(base[:i])
				b, e2 := strconv.Atoi(base[i+1:])
				if e1 != nil || e2 != nil || a > b {
					return 0, false, fmt.Errorf("invalid cron range %q", part)
				}
				lo, hi = a, b
			} else {
				a, err := strconv.Atoi(base)
				if err != nil {
					return 0, false, fmt.Errorf("invalid cron value %q", part)
				}
				lo, hi = a, a
				if step > 1 {
					hi = max
				}
			}
		}
		if lo < min || hi > max {
			return 0, false, fmt.Errorf("cron value out of range in %q", part)
		}
		for v := lo; v <= hi; v += step {
			mask |= 1 << uint(v)
		}
	}
	return mask, anyVal, nil
}

// Parse 解析五段式 cron 表达式。
func Parse(spec string) (*Schedule, error) {
	fields := strings.Fields(strings.TrimSpace(spec))
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron must have 5 fields (minute hour day month weekday), got %d", len(fields))
	}
	minute, _, err := parseField(fields[0], 0, 59)
	if err != nil {
		return nil, fmt.Errorf("minute: %w", err)
	}
	hour, _, err := parseField(fields[1], 0, 23)
	if err != nil {
		return nil, fmt.Errorf("hour: %w", err)
	}
	dom, domAny, err := parseField(fields[2], 1, 31)
	if err != nil {
		return nil, fmt.Errorf("day: %w", err)
	}
	month, _, err := parseField(fields[3], 1, 12)
	if err != nil {
		return nil, fmt.Errorf("month: %w", err)
	}
	dow, dowAny, err := parseField(strings.ReplaceAll(fields[4], "7", "0"), 0, 6)
	if err != nil {
		return nil, fmt.Errorf("weekday: %w", err)
	}
	return &Schedule{minute: minute, hour: uint32(hour), dom: uint32(dom), month: uint16(month),
		dow: uint8(dow), domAny: domAny, dowAny: dowAny, spec: strings.TrimSpace(spec)}, nil
}

func (s *Schedule) dayMatches(t time.Time) bool {
	domOK := s.dom&(1<<uint(t.Day())) != 0
	dowOK := s.dow&(1<<uint(t.Weekday())) != 0
	switch {
	case s.domAny && s.dowAny:
		return true
	case s.domAny:
		return dowOK
	case s.dowAny:
		return domOK
	default:
		return domOK || dowOK
	}
}

// Next 返回严格晚于 after 的下一次触发时刻（分钟粒度，秒与纳秒归零）。
func (s *Schedule) Next(after time.Time) time.Time {
	t := after.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(2, 0, 0)
	for t.Before(limit) {
		if s.month&(1<<uint(t.Month())) == 0 {
			// 跳到下个月 1 号 00:00。
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if s.hour&(1<<uint(t.Hour())) == 0 {
			// Truncate(time.Hour) aligns in UTC, skipping local :00 for fractional offsets.
			t = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			continue
		}
		if s.minute&(1<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

// Spec 返回原始表达式。
func (s *Schedule) Spec() string { return s.spec }
