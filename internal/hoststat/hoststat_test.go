package hoststat

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

const meminfo = "MemTotal:        8000 kB\nMemFree:          100 kB\nMemAvailable:    6000 kB\nHugePages_Total:       0\n"

func fake(t *testing.T) (s *Sampler, write func(name, body string), later func(time.Duration)) {
	t.Helper()
	dir, now := t.TempDir(), time.Unix(1000, 0)
	write = func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("meminfo", meminfo)
	return &Sampler{MinGap: 2 * time.Second, proc: dir, now: func() time.Time { return now }}, write, func(d time.Duration) { now = now.Add(d) }
}

func TestSample(t *testing.T) {
	s, write, later := fake(t)
	const cpus = "cpu0 1 1 1 1 1 1 1 1 0 0\ncpu1 1 1 1 1 1 1 1 1 0 0\nintr 5\ncpux\n"
	write("stat", "cpu  100 0 100 700 100 0 0 0 0 0\n"+cpus)
	u := s.Sample()
	if u == nil || u.CPUCores != nil || *u.MemoryBytes != 2000<<10 || u.Capacity.CPUMillis != 2000 || u.Capacity.MemBytes != 8000<<10 {
		t.Fatalf("first: %+v", u)
	}
	// Of 400 ticks on 2 CPUs: 60 user, 30 system, 10 softirq; 200 idle, 60
	// waiting for the disk, and 40 stolen. Guest time is in user already.
	write("stat", "cpu  160 0 130 900 160 0 10 40 50 0\n"+cpus)
	later(time.Second)
	if got := s.Sample(); got != u {
		t.Errorf("sampled again after a second: %+v", got)
	}
	later(time.Second)
	if u = s.Sample(); u == nil || u.CPUCores == nil || math.Abs(*u.CPUCores-0.5) > 1e-9 {
		t.Fatalf("second: %+v", u)
	}
	// Nothing ran: 0, which is not the same as unknown.
	write("stat", "cpu  160 0 130 1300 160 0 10 40 50 0\n"+cpus)
	later(2 * time.Second)
	if u = s.Sample(); u == nil || u.CPUCores == nil || *u.CPUCores != 0 {
		t.Errorf("idle: %+v", u)
	}
	// Waiting time can go back a little.
	write("stat", "cpu  170 0 130 1300 100 0 10 140 50 0\n"+cpus)
	later(2 * time.Second)
	if u = s.Sample(); u == nil || u.CPUCores == nil || *u.CPUCores < 0 || *u.CPUCores > 2 {
		t.Errorf("waiting went back: %+v", u)
	}
	for name, stat := range map[string]string{
		"counters started again": "cpu  1 0 1 7 1 0 0 0 0 0\n" + cpus,
		"a CPU was added":        "cpu  200 0 200 2400 200 0 20 200 0 0\ncpu2 1\n" + cpus,
	} {
		write("stat", stat)
		later(2 * time.Second)
		if u = s.Sample(); u == nil || u.CPUCores != nil || u.MemoryBytes == nil {
			t.Errorf("%s: %+v", name, u)
		}
	}
}

func TestSampleUnreadable(t *testing.T) {
	const good = "cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 1\n"
	for name, c := range map[string][2]string{
		"no CPU line":        {"intr 5\n", meminfo},
		"short CPU line":     {"cpu 1 2 3\ncpu0 1\n", meminfo},
		"not a number":       {"cpu  x 0 100 700 100 0 0 0 0 0\ncpu0 1\n", meminfo},
		"no MemAvailable":    {good, "MemTotal: 8000 kB\n"},
		"memory not numbers": {good, "MemTotal: x kB\nMemAvailable: 1 kB\n"},
	} {
		s, write, later := fake(t)
		write("stat", good)
		if s.Sample() == nil {
			t.Fatal("good files")
		}
		write("stat", c[0])
		write("meminfo", c[1])
		later(2 * time.Second)
		if u := s.Sample(); u != nil {
			t.Errorf("%s: %+v", name, u)
		}
		// No rate over the time that was not read.
		write("stat", good)
		write("meminfo", meminfo)
		later(2 * time.Second)
		if u := s.Sample(); u == nil || u.CPUCores != nil {
			t.Errorf("%s, then readable: %+v", name, u)
		}
	}
}

// The real /proc, with one CPU kept busy.
func TestHost(t *testing.T) {
	if _, err := os.Stat("/proc/meminfo"); err != nil {
		t.Skip("no /proc")
	}
	s := NewSampler(0)
	if s.Sample() == nil {
		t.Fatal("cannot read /proc")
	}
	for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); {
	}
	u := s.Sample()
	if u == nil || u.CPUCores == nil || *u.CPUCores < 0.5 || *u.CPUCores > float64(u.Capacity.CPUMillis)/1000 {
		t.Fatalf("%+v", u)
	}
	if u.Capacity.CPUMillis < 1000 || int(u.Capacity.CPUMillis/1000) < runtime.NumCPU() || *u.MemoryBytes == 0 || int64(*u.MemoryBytes) >= u.Capacity.MemBytes {
		t.Errorf("capacity %+v, memory %d, %d CPUs", u.Capacity, *u.MemoryBytes, runtime.NumCPU())
	}
}
