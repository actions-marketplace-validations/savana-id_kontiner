// Package cron parses five-field cron expressions (minute hour
// day-of-month month day-of-week) and computes their next activation.
//
// Fields accept *, numbers, ranges (1-5), lists (1,15), and steps (*/10,
// 0-30/5); months and weekdays also accept three-letter names (jan, mon).
// Day-of-week 0 and 7 are Sunday. As in classic cron, when both
// day-of-month and day-of-week are restricted a day matching either runs.
// Shorthands: @yearly (@annually), @monthly, @weekly, @daily (@midnight),
// @hourly.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed cron expression.
type Schedule struct {
	minute, hour, dom, month, dow uint64 // bit i set: value i matches
	domStar, dowStar              bool
}

var shorthands = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

var (
	monthNames = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
		"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
	dayNames = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}
)

// Parse parses a cron expression.
func Parse(expr string) (Schedule, error) {
	expr = strings.TrimSpace(expr)
	if s, ok := shorthands[strings.ToLower(expr)]; ok {
		expr = s
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return Schedule{}, fmt.Errorf("cron %q: want 5 fields (minute hour day-of-month month day-of-week) or @daily-style shorthand", expr)
	}
	var s Schedule
	var err error
	if s.minute, err = field(f[0], 0, 59, nil); err != nil {
		return Schedule{}, fmt.Errorf("cron %q: minute: %w", expr, err)
	}
	if s.hour, err = field(f[1], 0, 23, nil); err != nil {
		return Schedule{}, fmt.Errorf("cron %q: hour: %w", expr, err)
	}
	if s.dom, err = field(f[2], 1, 31, nil); err != nil {
		return Schedule{}, fmt.Errorf("cron %q: day of month: %w", expr, err)
	}
	if s.month, err = field(f[3], 1, 12, monthNames); err != nil {
		return Schedule{}, fmt.Errorf("cron %q: month: %w", expr, err)
	}
	if s.dow, err = field(f[4], 0, 7, dayNames); err != nil {
		return Schedule{}, fmt.Errorf("cron %q: day of week: %w", expr, err)
	}
	if s.dow&(1<<7) != 0 { // 7 is Sunday too
		s.dow |= 1
	}
	s.domStar, s.dowStar = isStar(f[2]), isStar(f[4])
	return s, nil
}

func isStar(f string) bool { return f == "*" || f == "?" || strings.HasPrefix(f, "*/") }

func field(f string, lo, hi int, names map[string]int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(f, ",") {
		rng, step := part, 1
		if i := strings.IndexByte(part, '/'); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("bad step in %q", part)
			}
			rng, step = part[:i], n
		}
		var a, b int
		switch {
		case rng == "*" || rng == "?":
			a, b = lo, hi
		case strings.Contains(rng, "-"):
			x, y, _ := strings.Cut(rng, "-")
			var err error
			if a, err = value(x, names); err != nil {
				return 0, err
			}
			if b, err = value(y, names); err != nil {
				return 0, err
			}
		default:
			v, err := value(rng, names)
			if err != nil {
				return 0, err
			}
			a, b = v, v
			if step > 1 { // "5/15" means 5-hi/15
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return 0, fmt.Errorf("%q out of range %d-%d", part, lo, hi)
		}
		for v := a; v <= b; v += step {
			bits |= 1 << v
		}
	}
	return bits, nil
}

func value(s string, names map[string]int) (int, error) {
	if v, ok := names[strings.ToLower(s)]; ok {
		return v, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("bad value %q", s)
	}
	return v, nil
}

func (s Schedule) dayMatches(t time.Time) bool {
	dom := s.dom&(1<<t.Day()) != 0
	dow := s.dow&(1<<int(t.Weekday())) != 0
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dow
	case s.dowStar:
		return dom
	default:
		return dom || dow
	}
}

// Next returns the first activation strictly after t, in t's location, or
// the zero time when none exists within five years (e.g. "0 0 30 2 *").
// A wall time skipped by a daylight-saving jump does not run that day; one
// repeated by the jump back runs once.
func (s Schedule) Next(t time.Time) time.Time {
	loc := t.Location()
	t = t.Truncate(time.Minute).Add(time.Minute)
	end := t.AddDate(5, 0, 0)
	for t.Before(end) {
		if s.month&(1<<int(t.Month())) == 0 {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if s.hour&(1<<t.Hour()) == 0 {
			next := time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			if !next.After(t) { // repeated hour at a DST fall-back
				next = t.Add(time.Hour).Truncate(time.Hour)
			}
			t = next
			continue
		}
		if s.minute&(1<<t.Minute()) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
