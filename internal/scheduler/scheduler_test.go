package scheduler

import (
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/cluster"
)

func node(name string, cpu, mem int64) cluster.Node {
	return cluster.Node{
		Name:          name,
		Arch:          "amd64",
		Allocatable:   cluster.Resources{CPUMillis: cpu, MemBytes: mem},
		FreeDiskBytes: 100 << 30,
	}
}

func TestFitReasons(t *testing.T) {
	req := Request{Resources: cluster.Resources{CPUMillis: 500, MemBytes: 256 << 20}, Arch: "amd64", DiskBytes: 1 << 30}

	cases := []struct {
		name   string
		mutate func(*cluster.Node)
		wantOK bool
	}{
		{"ok", func(*cluster.Node) {}, true},
		{"cordoned", func(n *cluster.Node) { n.Cordoned = true }, false},
		{"draining", func(n *cluster.Node) { n.Draining = true }, false},
		{"arch", func(n *cluster.Node) { n.Arch = "arm64" }, false},
		{"cpu", func(n *cluster.Node) { n.Allocatable.CPUMillis = 100 }, false},
		{"mem", func(n *cluster.Node) { n.Allocatable.MemBytes = 1 << 20 }, false},
		{"disk", func(n *cluster.Node) { n.FreeDiskBytes = 0 }, false},
	}
	for _, c := range cases {
		n := node("w", 1000, 1<<30)
		c.mutate(&n)
		ok, why := Fit(n, req)
		if ok != c.wantOK {
			t.Errorf("%s: Fit ok = %v, want %v (reason %q)", c.name, ok, c.wantOK, why)
		}
		if !ok && why == "" {
			t.Errorf("%s: expected a non-empty reason", c.name)
		}
	}
}

func TestFitLabelAndVolume(t *testing.T) {
	n := node("w", 1000, 1<<30)
	n.Labels = map[string]string{"zone": "a"}
	n.Volumes = []string{"notes-data"}

	if ok, _ := Fit(n, Request{NodeSelector: map[string]string{"zone": "b"}}); ok {
		t.Error("label mismatch should not fit")
	}
	if ok, _ := Fit(n, Request{NodeSelector: map[string]string{"zone": "a"}}); !ok {
		t.Error("label match should fit")
	}
	if ok, _ := Fit(n, Request{RequiredVolumes: []string{"missing"}}); ok {
		t.Error("missing volume should not fit")
	}
	if ok, _ := Fit(n, Request{RequiredVolumes: []string{"notes-data"}}); !ok {
		t.Error("present volume should fit")
	}
}

func TestScheduleSpread(t *testing.T) {
	nodes := []cluster.Node{node("a", 4000, 8<<30), node("b", 4000, 8<<30)}
	req := Request{Resources: cluster.Resources{CPUMillis: 500, MemBytes: 256 << 20}, Arch: "amd64"}

	res := Schedule(req, 3, nodes)
	if len(res.Placements) != 3 || len(res.Unschedulable) != 0 {
		t.Fatalf("placements=%v unschedulable=%v", res.Placements, res.Unschedulable)
	}
	counts := map[string]int{}
	for _, p := range res.Placements {
		counts[p]++
	}
	// 3 replicas over 2 nodes should spread 2/1, not 3/0.
	if counts["a"] == 3 || counts["b"] == 3 {
		t.Errorf("replicas not spread: %v", counts)
	}
	if counts["a"]+counts["b"] != 3 {
		t.Errorf("lost a placement: %v", counts)
	}
}

func TestScheduleCapacityExhausted(t *testing.T) {
	// One node with room for exactly one replica.
	nodes := []cluster.Node{node("a", 500, 1<<30)}
	req := Request{Resources: cluster.Resources{CPUMillis: 500, MemBytes: 256 << 20}, Arch: "amd64"}

	res := Schedule(req, 2, nodes)
	if len(res.Placements) != 1 {
		t.Errorf("placements = %v, want 1", res.Placements)
	}
	if len(res.Unschedulable) != 1 {
		t.Fatalf("unschedulable = %v, want 1", res.Unschedulable)
	}
	if _, ok := res.Unschedulable[0].Reasons["a"]; !ok {
		t.Errorf("expected a reason for node a: %v", res.Unschedulable[0].Reasons)
	}
}

func TestScheduleVolumeLocalityPins(t *testing.T) {
	a := node("a", 4000, 8<<30)
	b := node("b", 4000, 8<<30)
	b.Volumes = []string{"notes-data"}
	nodes := []cluster.Node{a, b}

	req := Request{
		Resources:       cluster.Resources{CPUMillis: 500, MemBytes: 256 << 20},
		Arch:            "amd64",
		RequiredVolumes: []string{"notes-data"},
	}
	res := Schedule(req, 1, nodes)
	if len(res.Placements) != 1 || res.Placements[0] != "b" {
		t.Errorf("stateful replica should pin to node b: %v", res.Placements)
	}
}

// A moved volume's ownership record overrides the copies nodes report: a
// stale copy left on another node must not attract the replica.
func TestFitVolumeOwnerPins(t *testing.T) {
	a, b := node("a", 4000, 8<<30), node("b", 4000, 8<<30)
	a.Volumes, b.Volumes = []string{"data"}, []string{"data"}
	req := Request{Resources: cluster.Resources{CPUMillis: 100}, RequiredVolumes: []string{"data"},
		VolumeOwners: map[string]string{"data": "b"}}
	if ok, why := Fit(a, req); ok || !strings.Contains(why, "owned by b") {
		t.Errorf("stale copy on a accepted: %v %q", ok, why)
	}
	if ok, why := Fit(b, req); !ok {
		t.Errorf("owner refused: %q", why)
	}
}
