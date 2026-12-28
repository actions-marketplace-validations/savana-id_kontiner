package master

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
)

func TestInstanceUsage(t *testing.T) {
	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	ptr := func(c float64, m uint64) (*float64, *uint64) { return &c, &m }
	cpu, mem := ptr(0.25, 64<<20)
	noCPU, noMem := ptr(0, 0)
	const fresh, old = `"reportedAt":"2026-12-28T00:59:30Z"}`, `"reportedAt":"2026-12-28T00:59:29Z"}`
	for name, c := range map[string]struct {
		change func(*Assignment)
		want   string
	}{
		"used":              {func(*Assignment) {}, `{"cpuCores":0.25,"memoryBytes":67108864,` + fresh},
		"uses nothing":      {func(a *Assignment) { a.Status.CPUCores, a.Status.MemoryBytes = noCPU, noMem }, `{"cpuCores":0,"memoryBytes":0,` + fresh},
		"no CPU rate yet":   {func(a *Assignment) { a.Status.CPUCores = nil }, `{"memoryBytes":67108864,` + fresh},
		"not measured":      {func(a *Assignment) { a.Status.CPUCores, a.Status.MemoryBytes = nil, nil }, `{` + fresh},
		"old report":        {func(a *Assignment) { a.Status.ReportedAt = now.Add(-HeartbeatGrace - time.Second) }, `{` + old},
		"ended":             {func(a *Assignment) { a.Status.Phase = instance.PhaseFailed }, `{` + fresh},
		"node fenced since": {func(a *Assignment) { a.Status.FenceEpoch = 1 }, `{` + fresh},
		"node gone":         {func(a *Assignment) { a.Node = "gone" }, `{` + fresh},
		"earlier placement": {func(a *Assignment) { a.Status.PlacementGeneration = 1 }, `null`},
		"no report":         {func(a *Assignment) { a.Status = nil }, `null`},
	} {
		a := Assignment{Assignment: cluster.Assignment{Node: "a", PlacementGeneration: 2}, Status: &InstanceStatus{PlacementGeneration: 2, FenceEpoch: 2,
			Phase: instance.PhaseReady, CPUCores: cpu, MemoryBytes: mem, ReportedAt: now.Add(-HeartbeatGrace)}}
		c.change(&a)
		raw, err := json.Marshal(usage(a, map[string]cluster.Node{"a": {Name: "a", FenceEpoch: 2}}, now))
		if err != nil || string(raw) != c.want {
			t.Errorf("%s: %s, want %s", name, raw, c.want)
		}
	}
}

// Both lists of instances have the usage, and none before the first report.
func TestInstanceUsageLists(t *testing.T) {
	l := newLab(t, node("a", 4000))
	cores := 0.0
	l.cores = &cores
	op := l.applyDoc(cronDoc("@daily", "job", "", false))
	check := func(when string, want bool) {
		t.Helper()
		st, err := l.m.GetBoxStatus("shop")
		if err != nil {
			t.Fatal(err)
		}
		ins, err := l.m.ListInstances()
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Instances) != 1 || len(ins) != 1 {
			t.Fatalf("%s: %d and %d instances", when, len(st.Instances), len(ins))
		}
		for _, u := range []*InstanceUsage{st.Instances[0].Usage, ins[0].Usage} {
			if (u != nil) != want || want && (u.CPUCores == nil || *u.CPUCores != 0 || u.MemoryBytes != nil || u.ReportedAt.IsZero()) {
				t.Errorf("%s: %+v", when, u)
			}
		}
		if raw, _ := json.Marshal(ins); strings.Contains(string(raw), "usage") != want {
			t.Errorf("%s: %s", when, raw)
		}
	}
	for i := 0; i < 5; i++ {
		if all, _, _ := l.m.assignments(); len(all) > 0 {
			break
		}
		if err := l.m.Reconcile(l.now); err != nil {
			t.Fatal(err)
		}
	}
	check("placed", false)
	l.until(op.ID, nil)
	check("running", true)
}
