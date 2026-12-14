package cgroupstat

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeCgroup(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadFullCgroup(t *testing.T) {
	dir := t.TempDir()
	writeCgroup(t, dir, map[string]string{
		"cpu.stat": "usage_usec 1500000\nuser_usec 1000000\nsystem_usec 500000\n" +
			"nr_periods 40\nnr_throttled 3\nthrottled_usec 120000\n",
		"memory.current": "52428800\n",
		"memory.peak":    "73400320\n",
		"memory.events":  "low 0\nhigh 0\nmax 2\noom 1\noom_kill 1\n",
	})
	st, err := Read(dir, time.Unix(100, 0))
	if err != nil {
		t.Fatal(err)
	}
	if st.CPUUsageUsec != 1500000 || st.NrPeriods != 40 || st.NrThrottled != 3 || st.ThrottledUsec != 120000 {
		t.Errorf("cpu = %+v", st)
	}
	if !st.HasMemoryStats || st.MemoryCurrent != 52428800 || !st.HasMemoryPeak || st.MemoryPeak != 73400320 || st.OOMKills != 1 {
		t.Errorf("memory = %+v", st)
	}
}

func TestReadWithoutMemoryController(t *testing.T) {
	dir := t.TempDir()
	writeCgroup(t, dir, map[string]string{"cpu.stat": "usage_usec 10\n"})
	st, err := Read(dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if st.HasMemoryStats || st.HasMemoryPeak {
		t.Errorf("memory flags set without memory files: %+v", st)
	}
}

func TestReadMissingCgroup(t *testing.T) {
	if _, err := Read(filepath.Join(t.TempDir(), "gone"), time.Now()); !errors.Is(err, ErrNoCgroup) {
		t.Errorf("err = %v, want ErrNoCgroup", err)
	}
}

func TestReadRejectsMalformed(t *testing.T) {
	dir := t.TempDir()
	writeCgroup(t, dir, map[string]string{"cpu.stat": "nr_periods 1\n"})
	if _, err := Read(dir, time.Now()); err == nil {
		t.Error("cpu.stat without usage_usec accepted")
	}
	writeCgroup(t, dir, map[string]string{"cpu.stat": "usage_usec abc\n"})
	if _, err := Read(dir, time.Now()); err == nil {
		t.Error("non-numeric usage accepted")
	}
}

func TestCPUCores(t *testing.T) {
	t0 := time.Unix(0, 0)
	prev := Stat{At: t0, CPUUsageUsec: 1_000_000}
	// 3 CPU-seconds over 10 s = 0.3 cores.
	cur := Stat{At: t0.Add(10 * time.Second), CPUUsageUsec: 4_000_000}
	cores, ok := CPUCores(prev, cur)
	if !ok || math.Abs(cores-0.3) > 1e-9 {
		t.Errorf("cores = %v ok=%v, want 0.3", cores, ok)
	}
	if _, ok := CPUCores(cur, prev); ok {
		t.Error("negative interval accepted")
	}
	reset := Stat{At: t0.Add(20 * time.Second), CPUUsageUsec: 5}
	if _, ok := CPUCores(cur, reset); ok {
		t.Error("counter reset produced a rate")
	}
}

func TestSamplerRatesAndForget(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	s := NewSampler()
	s.now = func() time.Time { return now }

	writeCgroup(t, dir, map[string]string{"cpu.stat": "usage_usec 0\n"})
	u, err := s.Sample("i1", dir)
	if err != nil || u.HasCores {
		t.Fatalf("first sample: %+v %v (want no rate yet)", u, err)
	}
	now = now.Add(5 * time.Second)
	writeCgroup(t, dir, map[string]string{"cpu.stat": "usage_usec 10000000\n"}) // 10 s CPU / 5 s
	u, err = s.Sample("i1", dir)
	if err != nil || !u.HasCores || math.Abs(u.Cores-2) > 1e-9 {
		t.Fatalf("second sample: %+v %v, want 2 cores", u, err)
	}

	// Cgroup removed: error and state dropped, so a recreated cgroup starts fresh.
	os.RemoveAll(dir)
	if _, err := s.Sample("i1", dir); !errors.Is(err, ErrNoCgroup) {
		t.Fatalf("err = %v", err)
	}
	writeCgroup(t, dir, map[string]string{"cpu.stat": "usage_usec 1\n"})
	if u, _ := s.Sample("i1", dir); u.HasCores {
		t.Error("rate computed across a removed cgroup")
	}
}

func TestSamplerRetain(t *testing.T) {
	s := NewSampler()
	s.last["a"], s.last["b"] = Stat{}, Stat{}
	s.Retain(map[string]bool{"a": true})
	if _, ok := s.last["b"]; ok || len(s.last) != 1 {
		t.Errorf("retain kept %v", s.last)
	}
}
