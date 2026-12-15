package cron

import (
	"testing"
	"time"
)

func TestNext(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct{ expr, from, want string }{
		{"* * * * *", "2026-12-15 10:00", "2026-12-15 10:01"},
		{"*/15 * * * *", "2026-12-15 10:07", "2026-12-15 10:15"},
		{"0 2 * * *", "2026-12-15 02:00", "2026-12-16 02:00"},
		{"30 9 * * mon-fri", "2026-12-18 10:00", "2026-12-21 09:30"}, // Fri -> Mon
		{"0 0 1 * *", "2026-12-15 00:00", "2027-01-01 00:00"},
		{"0 0 29 2 *", "2026-03-01 00:00", "2028-02-29 00:00"},
		{"0 0 * * 7", "2026-12-15 00:00", "2026-12-20 00:00"},    // 7 = Sunday
		{"0 0 13 * fri", "2026-12-14 00:00", "2026-12-18 00:00"}, // either matches
		{"@hourly", "2026-12-15 10:59", "2026-12-15 11:00"},
		{"5/20 1,3 * jan,dec *", "2026-12-31 03:50", "2027-01-01 01:05"},
	} {
		s, err := Parse(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if got := s.Next(at(c.from)); !got.Equal(at(c.want)) {
			t.Errorf("%s after %s = %s, want %s", c.expr, c.from, got.Format("2006-01-02 15:04"), c.want)
		}
	}
	never, _ := Parse("0 0 30 2 *")
	if got := never.Next(at("2026-01-01 00:00")); !got.IsZero() {
		t.Errorf("Feb 30 = %s", got)
	}
}

func TestTimeZone(t *testing.T) {
	jkt, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Skip(err)
	}
	s, _ := Parse("0 2 * * *")
	got := s.Next(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).In(jkt)) // 07:00 in Jakarta
	if want := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("got %s want %s", got.UTC(), want)
	}
}

func TestParseErrors(t *testing.T) {
	for _, e := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "*/0 * * * *", "5-1 * * * *", "x * * * *", "* * * * 8"} {
		if _, err := Parse(e); err == nil {
			t.Errorf("%q parsed", e)
		}
	}
}
