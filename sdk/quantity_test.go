package sdk

import (
	"testing"

	"github.com/savana-id/kontiner/internal/quantity"
)

// The SDK reads quantities as the master does. It has its own code because
// it uses no internal package outside its tests.
func TestQuantitiesAsTheMaster(t *testing.T) {
	for _, s := range []string{"", "0", "1", "2", "0.5", "1.2345", "250m", "0m", " 100m ", "-1", "-5m", "1.5m", "x", "m", "1e3"} {
		want, err := quantity.ParseCPUMillis(s)
		if err != nil {
			want = 0
		}
		if got := cpuMillis(s); got != want {
			t.Errorf("CPU %q: %d, want %d", s, got, want)
		}
	}
	for _, s := range []string{"", "0", "1048576", "64Ki", "128Mi", "2Gi", "1Ti", "5K", "5M", "5G", "5T", " 64 Mi ", "1.5Gi", "-1", "-1Mi", "Mi", "x", "1k", "1B"} {
		want, err := quantity.ParseMemoryBytes(s)
		if err != nil {
			want = 0
		}
		if got := memBytes(s); got != want {
			t.Errorf("memory %q: %d, want %d", s, got, want)
		}
	}
	for _, s := range []string{"NaN", "Inf", "1e300"} {
		if got := cpuMillis(s); got != 0 {
			t.Errorf("CPU %q: %d", s, got)
		}
	}
}
