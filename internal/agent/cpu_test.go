package agent

import (
	"context"
	"testing"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
)

type fakeCPU struct {
	cores    map[string]float64
	retained map[string]bool
}

func (f *fakeCPU) CPUCores(id string) (float64, bool) { c, ok := f.cores[id]; return c, ok }
func (f *fakeCPU) Retain(live map[string]bool)        { f.retained = live }

// Running instances report their CPU use; stopping, unsampled, and not
// started ones report none, and only running ones keep sampling state.
func TestStatusesReportCPU(t *testing.T) {
	ex := newFakeExec()
	assign := func(id string, stop bool) master.Assignment {
		return master.Assignment{Assignment: cluster.Assignment{InstanceID: id}, Stop: stop}
	}
	for _, id := range []string{"a", "b", "c"} {
		if err := ex.Start(context.Background(), assign(id, false)); err != nil {
			t.Fatal(err)
		}
	}
	cpu := &fakeCPU{cores: map[string]float64{"a": 0.25, "c": 1}}
	s := &Syncer{Exec: ex, CPU: cpu}
	got := map[string]*float64{}
	for _, st := range s.statuses([]master.Assignment{assign("a", false), assign("b", false), assign("c", true), assign("d", false)}) {
		got[st.InstanceID] = st.CPUCores
	}
	if got["a"] == nil || *got["a"] != 0.25 {
		t.Errorf("a: %v", got["a"])
	}
	for _, id := range []string{"b", "c", "d"} {
		if got[id] != nil {
			t.Errorf("%s reported CPU %v", id, *got[id])
		}
	}
	if len(cpu.retained) != 2 || !cpu.retained["a"] || !cpu.retained["b"] {
		t.Errorf("retained %v, want a and b", cpu.retained)
	}
}

type fakeCPUMem struct {
	fakeCPU
	mem map[string]uint64
}

func (f *fakeCPUMem) MemoryBytes(id string) (uint64, bool) { b, ok := f.mem[id]; return b, ok }

// A CPU source that also knows memory adds it for running instances only.
func TestStatusesReportMemory(t *testing.T) {
	ex := newFakeExec()
	assign := func(id string, stop bool) master.Assignment {
		return master.Assignment{Assignment: cluster.Assignment{InstanceID: id}, Stop: stop}
	}
	for _, id := range []string{"a", "c"} {
		if err := ex.Start(context.Background(), assign(id, false)); err != nil {
			t.Fatal(err)
		}
	}
	src := &fakeCPUMem{fakeCPU: fakeCPU{cores: map[string]float64{"a": 0.5}}, mem: map[string]uint64{"a": 100, "c": 200}}
	s := &Syncer{Exec: ex, CPU: src}
	got := map[string]*uint64{}
	for _, st := range s.statuses([]master.Assignment{assign("a", false), assign("c", true)}) {
		got[st.InstanceID] = st.MemoryBytes
	}
	if got["a"] == nil || *got["a"] != 100 || got["c"] != nil {
		t.Errorf("memory reports: a=%v c=%v", got["a"], got["c"])
	}
}
