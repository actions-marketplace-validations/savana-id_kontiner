// Package hoststat reads the CPU and memory use of the whole host from
// /proc. The worker sends it with its status report.
package hoststat

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
)

// cpuTimes are the counters of /proc/stat since boot, in clock ticks summed
// over every CPU.
type cpuTimes struct {
	idle, total uint64
	cpus        int
}

// Sampler keeps the previous counters, so that a sample has a CPU rate. It
// is not safe for concurrent use.
type Sampler struct {
	// MinGap keeps the counters of a rate at least this far apart: the use
	// over a shorter time is mostly noise. Sample answers with the previous
	// use until then.
	MinGap time.Duration

	proc string // /proc, or a test's directory
	now  func() time.Time
	at   time.Time
	prev *cpuTimes
	last *cluster.NodeUsage
}

// NewSampler returns a Sampler that reads the host's /proc.
func NewSampler(minGap time.Duration) *Sampler {
	return &Sampler{MinGap: minGap, proc: "/proc", now: time.Now}
}

// Sample returns the host's use, or nil when /proc cannot be read. The
// first sample has no CPU use yet.
func (s *Sampler) Sample() *cluster.NodeUsage {
	now := s.now()
	if s.last != nil && now.Sub(s.at) < s.MinGap {
		return s.last
	}
	cur, err := readCPU(filepath.Join(s.proc, "stat"))
	if err != nil {
		s.prev, s.last = nil, nil
		return nil
	}
	total, available, err := readMemory(filepath.Join(s.proc, "meminfo"))
	if err != nil {
		s.prev, s.last = nil, nil
		return nil
	}
	used := total - min(available, total)
	u := &cluster.NodeUsage{MemoryBytes: &used, Capacity: cluster.Resources{CPUMillis: int64(cur.cpus) * 1000, MemBytes: int64(total)}}
	if s.prev != nil {
		u.CPUCores = cores(*s.prev, cur)
	}
	s.at, s.prev, s.last = now, &cur, u
	return u
}

// cores is the average number of CPUs in use between two readings; nil when
// the counters do not tell: none moved, or one went back.
func cores(prev, cur cpuTimes) *float64 {
	if cur.total <= prev.total || cur.idle < prev.idle || cur.cpus != prev.cpus {
		return nil
	}
	total, idle := cur.total-prev.total, cur.idle-prev.idle
	c := float64(total-min(idle, total)) / float64(total) * float64(cur.cpus)
	return &c
}

// readCPU reads the first line of /proc/stat,
// "cpu user nice system idle iowait irq softirq steal guest guest_nice",
// and counts the "cpuN" lines after it.
func readCPU(path string) (cpuTimes, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return cpuTimes{}, err
	}
	var t cpuTimes
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], "cpu") {
			break // the CPUs come first
		}
		if f[0] != "cpu" {
			t.cpus++
			continue
		}
		if len(f) < 9 {
			return cpuTimes{}, errors.New("hoststat: short cpu line in " + path)
		}
		// Guest time, after steal, is part of user time already.
		for i, v := range f[1:9] {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return cpuTimes{}, err
			}
			t.total += n
			// Waiting for the disk is not use, and stolen time went to
			// another machine on the same hypervisor.
			if i == 3 || i == 4 || i == 7 {
				t.idle += n
			}
		}
	}
	if t.total == 0 || t.cpus == 0 {
		return cpuTimes{}, errors.New("hoststat: no CPU in " + path)
	}
	return t, nil
}

// readMemory returns MemTotal and MemAvailable in bytes. What is not
// available is in use: caches that can be dropped are not counted.
func readMemory(path string) (total, available uint64, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}
	found := 0
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) != 3 || f[2] != "kB" {
			continue
		}
		into := map[string]*uint64{"MemTotal:": &total, "MemAvailable:": &available}[f[0]]
		if into == nil {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			return 0, 0, err
		}
		*into = n << 10
		found++
	}
	if found != 2 || total == 0 {
		return 0, 0, errors.New("hoststat: no MemTotal and MemAvailable in " + path)
	}
	return total, available, nil
}
