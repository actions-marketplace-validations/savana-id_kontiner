package sdk

import (
	"math"
	"strconv"
	"strings"
)

// resourceList is a set of requests or limits as the manifest has them.
type resourceList struct {
	CPU    string `json:"cpu"`
	Memory string `json:"memory"`
}

// resources returns the quantities as numbers, 0 for one that is not set.
// The master only stores quantities that it can read.
func (l resourceList) resources() Resources {
	return Resources{CPUMillis: cpuMillis(l.CPU), MemBytes: memBytes(l.Memory)}
}

// cpuMillis reads a CPU quantity such as 250m, 0.5, or 2, as the master
// does; 0 when it cannot.
func cpuMillis(s string) int64 {
	s = strings.TrimSpace(s)
	if m, ok := strings.CutSuffix(s, "m"); ok {
		n, err := strconv.ParseInt(m, 10, 64)
		if err != nil {
			return 0
		}
		return max(n, 0)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !(f > 0 && f < math.MaxInt64/1000) {
		return 0
	}
	return int64(math.Round(f * 1000))
}

var memUnits = []struct {
	suffix string
	bytes  int64
}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"", 1}}

// memBytes reads a memory quantity such as 128Mi, 1G, or 1048576, as the
// master does; 0 when it cannot.
func memBytes(s string) int64 {
	s = strings.TrimSpace(s)
	for _, u := range memUnits {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(num), 10, 64)
			if err != nil {
				return 0
			}
			return max(n, 0) * u.bytes
		}
	}
	return 0
}
