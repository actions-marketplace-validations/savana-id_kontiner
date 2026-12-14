// Package quantity parses Kubernetes-style CPU and memory quantities used in
// Kontiner manifests into plain numeric values.
package quantity

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ParseCPUMillis parses a CPU quantity into millicores. A trailing "m" means
// milli (e.g. "250m" = 250); a bare or decimal value means whole cores (e.g.
// "0.5" = 500, "2" = 2000).
func ParseCPUMillis(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty cpu quantity")
	}
	if strings.HasSuffix(s, "m") {
		v, err := strconv.ParseInt(strings.TrimSuffix(s, "m"), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid cpu quantity %q: %w", s, err)
		}
		if v < 0 {
			return 0, fmt.Errorf("invalid cpu quantity %q: must not be negative", s)
		}
		return v, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid cpu quantity %q: %w", s, err)
	}
	if f < 0 {
		return 0, fmt.Errorf("invalid cpu quantity %q: must not be negative", s)
	}
	return int64(math.Round(f * 1000)), nil
}

var memSuffixes = []struct {
	suffix string
	mult   int64
}{
	{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
	{"K", 1_000}, {"M", 1_000_000}, {"G", 1_000_000_000}, {"T", 1_000_000_000_000},
}

// ParseMemoryBytes parses a memory quantity into bytes. Binary suffixes
// (Ki, Mi, Gi, Ti) and decimal suffixes (K, M, G, T) are supported; a bare
// number is bytes.
func ParseMemoryBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty memory quantity")
	}
	for _, m := range memSuffixes {
		if strings.HasSuffix(s, m.suffix) {
			num := strings.TrimSpace(strings.TrimSuffix(s, m.suffix))
			v, err := strconv.ParseInt(num, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid memory quantity %q: %w", s, err)
			}
			if v < 0 {
				return 0, fmt.Errorf("invalid memory quantity %q: must not be negative", s)
			}
			return v * m.mult, nil
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory quantity %q: %w", s, err)
	}
	if v < 0 {
		return 0, fmt.Errorf("invalid memory quantity %q: must not be negative", s)
	}
	return v, nil
}
