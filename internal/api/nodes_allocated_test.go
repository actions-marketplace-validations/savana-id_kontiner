package api

import (
	"encoding/json"
	"testing"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
)

// recode reads an answer into v.
func recode(answer map[string]any, v any) error {
	raw, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// A node's allocated CPU and memory are the requests of the instances placed
// on it, as the scheduler counts them.
func TestNodesReportAllocated(t *testing.T) {
	e := newEnv(t)
	op := e.role("alice", ca.RoleOperator)
	nodes := func() map[string]cluster.Resources {
		t.Helper()
		code, out := e.do(op, "GET", "/api/v1/nodes", nil)
		var list struct{ Items []cluster.Node }
		if err := recode(out, &list); code != 200 || err != nil || list.Items == nil {
			t.Fatalf("list: %d %s %v", code, out, err)
		}
		got := map[string]cluster.Resources{}
		for _, n := range list.Items {
			got[n.Name] = n.Allocated
		}
		return got
	}
	if got := nodes(); len(got) != 0 {
		t.Fatalf("no nodes: %v", got)
	}

	capacity := cluster.Resources{CPUMillis: 2000, MemBytes: 4 << 30}
	for _, name := range []string{"w1", "w2", "empty"} {
		if err := e.m.Nodes.Register(cluster.Node{Name: name, Allocatable: capacity}); err != nil {
			t.Fatal(err)
		}
	}
	place := func(id, node string, cpu, mem int64, stop bool) {
		t.Helper()
		raw, err := json.Marshal(master.Assignment{Box: "shop", Workload: "web", Stop: stop, Assignment: cluster.Assignment{
			InstanceID: id, Node: node, Resources: cluster.Resources{CPUMillis: cpu, MemBytes: mem}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.m.KV.Put("assign/"+id, raw, 0); err != nil {
			t.Fatal(err)
		}
	}
	place("a", "w1", 100, 64<<20, false)
	place("b", "w1", 250, 128<<20, false)
	place("c", "w1", 50, 32<<20, true) // holds its share until it is gone
	place("d", "w2", 500, 1<<30, false)
	place("e", "removed-node", 900, 2<<30, false)

	want := map[string]cluster.Resources{
		"w1": {CPUMillis: 400, MemBytes: 224 << 20}, "w2": {CPUMillis: 500, MemBytes: 1 << 30}, "empty": {},
	}
	got := nodes()
	if len(got) != len(want) {
		t.Errorf("nodes %v", got)
	}
	for name, res := range want {
		if got[name] != res {
			t.Errorf("list: %s has %+v allocated, want %+v", name, got[name], res)
		}
	}
	// The answers about one node agree with the list.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/nodes/w1"}, {"POST", "/api/v1/nodes/w1/cordon"}, {"POST", "/api/v1/nodes/w1/uncordon"},
	} {
		code, out := e.do(op, c.method, c.path, nil)
		var n cluster.Node
		if err := recode(out, &n); code != 200 || err != nil || n.Name != "w1" || n.Allocated != want["w1"] || n.Allocatable != capacity {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, out)
		}
	}
	if code, _ := e.do(op, "GET", "/api/v1/nodes/ghost", nil); code != 404 {
		t.Errorf("unknown node: %d", code)
	}
	// What is shown is not stored, so it cannot go stale.
	if n, err := e.m.Nodes.Get("w1"); err != nil || n.Allocated != (cluster.Resources{}) {
		t.Errorf("stored: %+v %v", n.Allocated, err)
	}
}
