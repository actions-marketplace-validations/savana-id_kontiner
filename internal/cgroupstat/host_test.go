package cgroupstat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHostCgroup reads the test process's own cgroup v2 on a real Linux host,
// burns CPU on one core, and checks the sampled rate. Skipped where cgroup v2
// is not mounted.
func TestHostCgroup(t *testing.T) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skip("no /proc/self/cgroup")
	}
	rel, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "0::")
	if !ok {
		t.Skip("not a cgroup v2 unified hierarchy")
	}
	dir := filepath.Join("/sys/fs/cgroup", rel)
	if _, err := os.Stat(filepath.Join(dir, "cpu.stat")); err != nil {
		t.Skip("cpu.stat not readable")
	}
	s := NewSampler()
	if _, err := s.Sample("self", dir); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	x := 0
	for time.Now().Before(deadline) {
		x++
	}
	_ = x
	u, err := s.Sample("self", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cgroup %s: %.2f cores, memory.current=%d (stats=%v) peak=%d oom_kill=%d",
		rel, u.Cores, u.MemoryCurrent, u.HasMemoryStats, u.MemoryPeak, u.OOMKills)
	// One busy goroutine ≈ 1 core; other processes in the same cgroup may add more.
	if !u.HasCores || u.Cores < 0.5 {
		t.Errorf("busy loop measured %.2f cores, want ≥ 0.5", u.Cores)
	}
}
