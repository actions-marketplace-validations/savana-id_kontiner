package quantity

import "testing"

func TestParseCPUMillis(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"250m", 250},
		{"500m", 500},
		{"0.5", 500},
		{"1", 1000},
		{"2", 2000},
		{"1.5", 1500},
		{" 250m ", 250},
	}
	for _, c := range cases {
		got, err := ParseCPUMillis(c.in)
		if err != nil {
			t.Errorf("ParseCPUMillis(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseCPUMillis(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "abc", "-1", "-5m", "5x"} {
		if _, err := ParseCPUMillis(bad); err == nil {
			t.Errorf("ParseCPUMillis(%q) = nil error, want error", bad)
		}
	}
}

func TestParseMemoryBytes(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"128Mi", 128 << 20},
		{"256Mi", 256 << 20},
		{"1Gi", 1 << 30},
		{"512", 512},
		{"1M", 1_000_000},
		{"2K", 2_000},
		{"1Ti", 1 << 40},
	}
	for _, c := range cases {
		got, err := ParseMemoryBytes(c.in)
		if err != nil {
			t.Errorf("ParseMemoryBytes(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseMemoryBytes(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "abc", "-1", "12Xi", "Mi"} {
		if _, err := ParseMemoryBytes(bad); err == nil {
			t.Errorf("ParseMemoryBytes(%q) = nil error, want error", bad)
		}
	}
}
