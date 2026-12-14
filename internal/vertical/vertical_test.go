package vertical

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cgroupstat"
	"github.com/savana-id/kontiner/internal/cluster"
)

var now = time.Unix(10_000_000, 0)

// series returns n observations, one per minute ending at now.
func series(n int, f func(i int) Observation) []Observation {
	out := make([]Observation, n)
	for i := range out {
		o := f(i)
		o.At = now.Add(-time.Duration(n-1-i) * time.Minute)
		out[i] = o
	}
	return out
}

var short = Policy{MinWindow: 30 * time.Minute, MinSamples: 30}

func cur(cpu int64, mem int64, cpuLim, memLim int64) Resources {
	return Resources{Requests: cluster.Resources{CPUMillis: cpu, MemBytes: mem}, Limits: cluster.Resources{CPUMillis: cpuLim, MemBytes: memLim}}
}

func TestFromStats(t *testing.T) {
	prev := cgroupstat.Stat{At: now, CPUUsageUsec: 0, NrPeriods: 100, NrThrottled: 10, OOMKills: 1}
	next := cgroupstat.Stat{At: now.Add(10 * time.Second), CPUUsageUsec: 5_000_000, NrPeriods: 200, NrThrottled: 60,
		MemoryCurrent: 100 * mib, MemoryPeak: 150 * mib, HasMemoryPeak: true, OOMKills: 3}
	o, ok := FromStats(prev, next)
	if !ok || o.CPUCores != 0.5 || o.ThrottledRatio != 0.5 || o.OOMKills != 2 || o.MemoryBytes != 150*mib {
		t.Errorf("observation = %+v ok=%v", o, ok)
	}
	if _, ok := FromStats(next, prev); ok {
		t.Error("backwards interval accepted")
	}
}

func TestInsufficientData(t *testing.T) {
	c := cur(500, 512*mib, 0, 0)
	r := Recommend(short, c, series(10, func(int) Observation { return Observation{CPUCores: 0.1} }), now)
	if r.Sufficient || r.Change || r.Resources != c || !strings.Contains(r.Reasons[0], "samples") {
		t.Errorf("few samples: %+v", r)
	}
	// Enough samples but over too short a span.
	obs := series(40, func(int) Observation { return Observation{CPUCores: 0.1} })
	for i := range obs {
		obs[i].At = now.Add(-time.Duration(39-i) * time.Second)
	}
	r = Recommend(short, c, obs, now)
	if r.Sufficient || !strings.Contains(r.Reasons[0], "observed") {
		t.Errorf("short span: %+v", r)
	}
}

// Sustained usage uses a high percentile, not the mean or a single spike.
func TestCPUUsesSustainedPercentile(t *testing.T) {
	obs := series(100, func(i int) Observation {
		cores := 0.2
		if i%10 == 0 {
			cores = 0.4 // 9 busier intervals (i=50 is the spike): p90 stays 0.2
		}
		if i == 50 {
			cores = 3 // one spike must not drive the request
		}
		return Observation{CPUCores: cores, MemoryBytes: 100 * mib}
	})
	r := Recommend(short, cur(1000, 512*mib, 0, 0), obs, now)
	// p90 = 0.2 → 0.2*1.15 = 230m.
	if !r.Sufficient || !r.Change || r.Requests.CPUMillis != 230 {
		t.Errorf("cpu = %dm, want 230m: %+v", r.Requests.CPUMillis, r)
	}
	// Memory: peak 100Mi * 1.2 = 120Mi.
	if r.Requests.MemBytes != 120*mib {
		t.Errorf("memory = %d MiB, want 120", r.Requests.MemBytes/mib)
	}
}

func TestMinimums(t *testing.T) {
	obs := series(60, func(int) Observation { return Observation{CPUCores: 0.0001, MemoryBytes: 1} })
	r := Recommend(short, cur(500, 512*mib, 0, 0), obs, now)
	if r.Requests.CPUMillis != 10 || r.Requests.MemBytes != 16*mib {
		t.Errorf("minimums: %+v", r.Requests)
	}
}

func TestHysteresisKeepsCurrent(t *testing.T) {
	// p90 0.2 → 230m; current 240m is within 10%.  Peak 100Mi → 120Mi; current 125Mi within 10%.
	obs := series(60, func(int) Observation { return Observation{CPUCores: 0.2, MemoryBytes: 100 * mib} })
	c := cur(240, 125*mib, 0, 0)
	r := Recommend(short, c, obs, now)
	if !r.Sufficient || r.Change || r.Resources != c {
		t.Errorf("within hysteresis changed: %+v", r)
	}
}

// OOM kills: the observed peak is capped by the limit, so raise beyond it.
func TestOOMRaisesMemory(t *testing.T) {
	obs := series(60, func(i int) Observation {
		o := Observation{CPUCores: 0.2, MemoryBytes: 256 * mib}
		if i == 30 {
			o.OOMKills = 1
		}
		return o
	})
	r := Recommend(short, cur(230, 256*mib, 0, 256*mib), obs, now)
	// request ≥ max(256*1.2, 256*1.2) = 308Mi (rounded up to MiB: 307.2 → 308); limit 384Mi.
	if !r.Change || r.Requests.MemBytes != 308*mib || r.Limits.MemBytes != 384*mib {
		t.Errorf("OOM: req %d MiB lim %d MiB: %+v", r.Requests.MemBytes/mib, r.Limits.MemBytes/mib, r)
	}
	if !strings.Contains(strings.Join(r.Reasons, ";"), "OOM") {
		t.Errorf("reasons: %v", r.Reasons)
	}
}

func TestThrottlingRaisesCPULimit(t *testing.T) {
	obs := series(60, func(int) Observation { return Observation{CPUCores: 0.2, MemoryBytes: 100 * mib, ThrottledRatio: 0.3} })
	r := Recommend(short, cur(230, 120*mib, 250, 0), obs, now)
	if !r.Change || r.Limits.CPUMillis != 380 { // 250*1.5=375 → 380m
		t.Errorf("throttle: limit %dm: %+v", r.Limits.CPUMillis, r)
	}
}

func TestLimitNeverBelowRequest(t *testing.T) {
	obs := series(60, func(int) Observation { return Observation{CPUCores: 1, MemoryBytes: 500 * mib} })
	r := Recommend(short, cur(100, 100*mib, 200, 200*mib), obs, now)
	if r.Limits.CPUMillis < r.Requests.CPUMillis || r.Limits.MemBytes < r.Requests.MemBytes {
		t.Errorf("limit below request: %+v", r.Resources)
	}
}

func TestOldObservationsIgnored(t *testing.T) {
	old := series(60, func(int) Observation { return Observation{CPUCores: 4, MemoryBytes: 4096 * mib} })
	for i := range old {
		old[i].At = old[i].At.Add(-30 * 24 * time.Hour)
	}
	recent := series(60, func(int) Observation { return Observation{CPUCores: 0.2, MemoryBytes: 100 * mib} })
	r := Recommend(short, cur(1000, 512*mib, 0, 0), append(old, recent...), now)
	if r.Requests.CPUMillis != 230 {
		t.Errorf("old data leaked into recommendation: %+v", r.Requests)
	}
}

// --- planning ---

const gib = 1 << 30

func node(name string, cpu, mem, usedCPU, usedMem int64, vols ...string) cluster.Node {
	return cluster.Node{Name: name, Arch: "amd64",
		Allocatable:   cluster.Resources{CPUMillis: cpu, MemBytes: mem},
		Allocated:     cluster.Resources{CPUMillis: usedCPU, MemBytes: usedMem},
		FreeDiskBytes: 100 * gib, Volumes: vols}
}

func TestStatelessBlockedBeforeAnyStop(t *testing.T) {
	nodes := []cluster.Node{node("a", 1000, 4*gib, 1000, 2*gib), node("b", 800, 4*gib, 0, 0)}
	w := Workload{Name: "web", Old: cluster.Resources{CPUMillis: 500, MemBytes: gib},
		Instances: []Instance{{"i1", "a"}, {"i2", "a"}}}
	// i1 → b (800 free ≥ 700). Then a has 500 free, b 100: i2 cannot fit.
	_, err := PlanResize(w, cluster.Resources{CPUMillis: 700, MemBytes: gib}, nodes)
	if !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "i2") {
		t.Fatalf("err = %v, want ErrNoCapacity naming i2", err)
	}
	// The caller's nodes are untouched by the simulation.
	if nodes[1].Allocated.CPUMillis != 0 || nodes[0].Allocated.CPUMillis != 1000 {
		t.Errorf("simulation mutated input: %+v", nodes)
	}
}

func TestStatelessRollingSteps(t *testing.T) {
	nodes := []cluster.Node{node("a", 2000, 8*gib, 1000, 2*gib), node("b", 2000, 8*gib, 0, 0)}
	w := Workload{Name: "web", Old: cluster.Resources{CPUMillis: 500, MemBytes: gib},
		Instances: []Instance{{"i1", "a"}, {"i2", "a"}}}
	p, err := PlanResize(w, cluster.Resources{CPUMillis: 700, MemBytes: gib}, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 2 || p.Steps[0].Kind != Rolling || p.Steps[0].To != "b" || p.Steps[1].Kind != Rolling {
		t.Errorf("plan = %+v", p)
	}
}

func TestStatefulInPlaceWhenHomeFits(t *testing.T) {
	// Home has 200m free; old instance frees 500m → 700m available for 600m.
	nodes := []cluster.Node{node("a", 1000, 4*gib, 800, 2*gib, "db-data"), node("b", 4000, 8*gib, 0, 0)}
	w := Workload{Name: "db", Stateful: true, Volumes: []string{"db-data"}, VolumeBytes: 10 * gib,
		Old: cluster.Resources{CPUMillis: 500, MemBytes: gib}, Instances: []Instance{{"d1", "a"}}}
	p, err := PlanResize(w, cluster.Resources{CPUMillis: 600, MemBytes: gib}, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 1 || p.Steps[0].Kind != InPlace || p.Steps[0].To != "a" {
		t.Errorf("plan = %+v (in-place preferred over move)", p)
	}
}

func TestStatefulMovesWhenHomeTooSmall(t *testing.T) {
	nodes := []cluster.Node{node("a", 1000, 4*gib, 800, 2*gib, "db-data"), node("b", 4000, 8*gib, 0, 0), node("c", 4000, 8*gib, 0, 0)}
	nodes[2].FreeDiskBytes = 1 * gib // too small for the volume
	w := Workload{Name: "db", Stateful: true, Volumes: []string{"db-data"}, VolumeBytes: 10 * gib,
		Old: cluster.Resources{CPUMillis: 500, MemBytes: gib}, Instances: []Instance{{"d1", "a"}}}
	p, err := PlanResize(w, cluster.Resources{CPUMillis: 2000, MemBytes: gib}, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 1 || p.Steps[0].Kind != MoveThenReplace || p.Steps[0].From != "a" || p.Steps[0].To != "b" {
		t.Errorf("plan = %+v, want move a→b (c lacks disk)", p)
	}
}

func TestStatefulMovesOffDrainingNode(t *testing.T) {
	nodes := []cluster.Node{node("a", 4000, 8*gib, 500, gib, "db-data"), node("b", 4000, 8*gib, 0, 0)}
	nodes[0].Draining = true
	w := Workload{Name: "db", Stateful: true, Volumes: []string{"db-data"}, VolumeBytes: gib,
		Old: cluster.Resources{CPUMillis: 500, MemBytes: gib}, Instances: []Instance{{"d1", "a"}}}
	p, err := PlanResize(w, cluster.Resources{CPUMillis: 600, MemBytes: gib}, nodes)
	if err != nil || p.Steps[0].Kind != MoveThenReplace || p.Steps[0].To != "b" {
		t.Errorf("plan = %+v err=%v", p, err)
	}
}

func TestStatefulBlocked(t *testing.T) {
	nodes := []cluster.Node{node("a", 1000, 4*gib, 800, 2*gib, "db-data"), node("b", 1000, 4*gib, 900, 0)}
	w := Workload{Name: "db", Stateful: true, Volumes: []string{"db-data"}, VolumeBytes: gib,
		Old: cluster.Resources{CPUMillis: 500, MemBytes: gib}, Instances: []Instance{{"d1", "a"}}}
	_, err := PlanResize(w, cluster.Resources{CPUMillis: 2000, MemBytes: gib}, nodes)
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v", err)
	}
	for _, n := range []string{"a:", "b:"} {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error should give a reason for node %s: %v", n, err)
		}
	}
}

func TestPlanRejectsBadInput(t *testing.T) {
	if _, err := PlanResize(Workload{}, cluster.Resources{}, nil); err == nil {
		t.Error("zero request accepted")
	}
	w := Workload{Instances: []Instance{{"i", "ghost"}}}
	if _, err := PlanResize(w, cluster.Resources{CPUMillis: 1, MemBytes: 1}, nil); err == nil {
		t.Error("instance on unknown node accepted")
	}
}

func TestBoardAndFormat(t *testing.T) {
	b := NewBoard()
	obs := series(60, func(int) Observation { return Observation{CPUCores: 0.2, MemoryBytes: 100 * mib} })
	c := cur(1000, 512*mib, 2000, 0)
	b.Set(Status{Workload: "web", Current: c, Recommendation: Recommend(short, c, obs, now)})
	b.Set(Status{Workload: "api", Current: c, Recommendation: Recommend(short, c, obs[:5], now)})
	st := b.Statuses()
	if len(st) != 2 || st[0].Workload != "api" {
		t.Fatalf("statuses = %+v", st)
	}
	out := Format(st)
	for _, want := range []string{"api ", "wait", "web ", "resize", "1000m→230m", "512Mi→120Mi", "2000m→2000m", "-→-"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	b.Forget("api")
	if len(b.Statuses()) != 1 {
		t.Error("Forget kept status")
	}
}
