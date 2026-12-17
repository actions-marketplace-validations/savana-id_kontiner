package master

import (
	"testing"

	"github.com/savana-id/kontiner/internal/metrics"
)

func sample(gs []metrics.Gauge, name string, labels map[string]string) (float64, bool) {
	for _, g := range gs {
		if g.Name != name {
			continue
		}
	next:
		for _, s := range g.Samples {
			for k, v := range labels {
				if s.Labels[k] != v {
					continue next
				}
			}
			return s.Value, true
		}
	}
	return 0, false
}

// The master lists every Box, workload, and instance with what it uses,
// from the workers' reports, so Prometheus needs to scrape only the master.
func TestWorkloadGauges(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.apply("1", 2).ID, nil)
	all, revs, _ := l.m.assignments()
	var id string
	for i, a := range all {
		cores, mem := 0.25, uint64(64<<20)
		a.Status.CPUCores, a.Status.MemoryBytes = &cores, &mem
		if err := l.m.putAssignment(a, revs[i]); err != nil {
			t.Fatal(err)
		}
		id = a.InstanceID
	}
	gs, err := l.m.collectMetrics(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w := map[string]string{"box": "shop", "workload": "web"}
	for state, want := range map[string]float64{"desired": 2, "running": 2, "ready": 2} {
		if v, ok := sample(gs, "kontiner_workload_replicas", map[string]string{"box": "shop", "workload": "web", "state": state}); !ok || v != want {
			t.Errorf("replicas %s = %v %v", state, v, ok)
		}
	}
	if v, ok := sample(gs, "kontiner_workload_resources", map[string]string{"box": "shop", "workload": "web", "resource": "cpu", "bound": "request"}); !ok || v != 0.5 {
		t.Errorf("cpu request = %v %v", v, ok)
	}
	if v, ok := sample(gs, "kontiner_box_revision", map[string]string{"box": "shop", "state": "succeeded"}); !ok || v != 1 {
		t.Errorf("succeeded revision = %v %v", v, ok)
	}
	if _, ok := sample(gs, "kontiner_instance_info", map[string]string{"instance_id": id, "worker": "a", "phase": "Ready", "revision": "1"}); !ok {
		t.Error("no instance info")
	}
	if v, ok := sample(gs, "kontiner_instance_cpu_cores", map[string]string{"instance_id": id}); !ok || v != 0.25 {
		t.Errorf("instance cpu = %v %v", v, ok)
	}
	if v, ok := sample(gs, "kontiner_instance_memory_bytes", w); !ok || v != 64<<20 {
		t.Errorf("instance memory = %v %v", v, ok)
	}
}
