// Package cgroupstat reads cgroup v2 accounting for an instance and turns the
// cumulative CPU counter into usage over time. The worker samples each running
// instance's cgroup; HPA uses the CPU rate relative to the CPU request, and
// vertical recommendations (KON-4.8) use memory peak, throttling, and OOM
// kills.
package cgroupstat

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Stat is one reading of an instance cgroup.
type Stat struct {
	At             time.Time
	CPUUsageUsec   uint64 // cpu.stat usage_usec (cumulative)
	NrPeriods      uint64 // cpu.stat nr_periods
	NrThrottled    uint64 // cpu.stat nr_throttled
	ThrottledUsec  uint64 // cpu.stat throttled_usec
	MemoryCurrent  uint64 // memory.current
	MemoryPeak     uint64 // memory.peak (0 when the kernel lacks it)
	OOMKills       uint64 // memory.events oom_kill
	HasMemoryPeak  bool
	HasMemoryStats bool
}

// ErrNoCgroup means the cgroup directory is gone (instance stopped).
var ErrNoCgroup = errors.New("cgroupstat: cgroup not found")

// Read reads cpu.stat and the memory files from a cgroup v2 directory. cpu.stat
// is required; memory files are optional because the memory controller may
// not be delegated.
func Read(dir string, now time.Time) (Stat, error) {
	st := Stat{At: now}
	cpu, err := readKeyed(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Stat{}, ErrNoCgroup
		}
		return Stat{}, err
	}
	usage, ok := cpu["usage_usec"]
	if !ok {
		return Stat{}, fmt.Errorf("cgroupstat: %s/cpu.stat has no usage_usec", dir)
	}
	st.CPUUsageUsec = usage
	st.NrPeriods = cpu["nr_periods"]
	st.NrThrottled = cpu["nr_throttled"]
	st.ThrottledUsec = cpu["throttled_usec"]

	if v, err := readUint(filepath.Join(dir, "memory.current")); err == nil {
		st.MemoryCurrent = v
		st.HasMemoryStats = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return Stat{}, err
	}
	if v, err := readUint(filepath.Join(dir, "memory.peak")); err == nil {
		st.MemoryPeak, st.HasMemoryPeak = v, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return Stat{}, err
	}
	if ev, err := readKeyed(filepath.Join(dir, "memory.events")); err == nil {
		st.OOMKills = ev["oom_kill"]
	} else if !errors.Is(err, os.ErrNotExist) {
		return Stat{}, err
	}
	return st, nil
}

func readUint(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(b))
	if s == "max" {
		return 0, fmt.Errorf("cgroupstat: %s is unlimited, not a counter", path)
	}
	return strconv.ParseUint(s, 10, 64)
}

// readKeyed parses "key value" lines (cpu.stat, memory.events).
func readKeyed(path string) (map[string]uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]uint64{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("cgroupstat: %s: %q: %w", path, sc.Text(), err)
		}
		out[fields[0]] = v
	}
	return out, sc.Err()
}

// CPUCores returns the average CPU cores used between two readings of the same
// cgroup. ok is false when there is no usable interval: no time passed, or the
// counter went backwards (the cgroup was recreated under the same path).
func CPUCores(prev, cur Stat) (cores float64, ok bool) {
	elapsed := cur.At.Sub(prev.At)
	if elapsed <= 0 || cur.CPUUsageUsec < prev.CPUUsageUsec {
		return 0, false
	}
	used := time.Duration(cur.CPUUsageUsec-prev.CPUUsageUsec) * time.Microsecond
	return used.Seconds() / elapsed.Seconds(), true
}

// Sampler keeps the previous reading per instance so each Sample yields a CPU
// rate. It is safe for concurrent use.
type Sampler struct {
	mu   sync.Mutex
	last map[string]Stat
	read func(dir string, now time.Time) (Stat, error)
	now  func() time.Time
}

// NewSampler returns a Sampler reading real cgroup files.
func NewSampler() *Sampler {
	return &Sampler{last: map[string]Stat{}, read: Read, now: time.Now}
}

// Usage is one instance's sampled usage.
type Usage struct {
	Stat
	Cores    float64 // CPU cores over the last interval
	HasCores bool    // false on the first sample or after a counter reset
}

// Sample reads the instance cgroup and returns usage since its previous sample.
// The first sample of an instance has no rate yet.
func (s *Sampler) Sample(instanceID, dir string) (Usage, error) {
	st, err := s.read(dir, s.now())
	if err != nil {
		if errors.Is(err, ErrNoCgroup) {
			s.Forget(instanceID)
		}
		return Usage{}, err
	}
	s.mu.Lock()
	prev, had := s.last[instanceID]
	s.last[instanceID] = st
	s.mu.Unlock()
	u := Usage{Stat: st}
	if had {
		u.Cores, u.HasCores = CPUCores(prev, st)
	}
	return u, nil
}

// Forget drops an instance's state (call when the instance is removed).
func (s *Sampler) Forget(instanceID string) {
	s.mu.Lock()
	delete(s.last, instanceID)
	s.mu.Unlock()
}

// Retain drops state for every instance not in live, bounding memory when
// instances disappear without an explicit Forget.
func (s *Sampler) Retain(live map[string]bool) {
	s.mu.Lock()
	for id := range s.last {
		if !live[id] {
			delete(s.last, id)
		}
	}
	s.mu.Unlock()
}
