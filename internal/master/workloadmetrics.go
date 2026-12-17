package master

import (
	"strconv"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/metrics"
	"github.com/savana-id/kontiner/internal/quantity"
)

// workloadGauges lists every Box, Workload, and instance with what they
// use, from the master's own records: the workers report each instance's
// CPU and memory with its status, so Prometheus needs to scrape only the
// master. Every series carries box and workload as separate labels; an
// instance is instance_id, since Prometheus sets the instance label to the
// scrape target.
func (m *Master) workloadGauges() ([]metrics.Gauge, error) {
	s, err := m.snapshot()
	if err != nil {
		return nil, err
	}
	revision := metrics.Gauge{Name: "kontiner_box_revision", Help: "A Box's desired revision and its last successful one (state=desired|succeeded)."}
	replicas := metrics.Gauge{Name: "kontiner_workload_replicas", Help: "A workload's replicas: desired, running (started, not stopping), and ready."}
	resources := metrics.Gauge{Name: "kontiner_workload_resources", Help: "Per-replica CPU (cores) and memory (bytes) a workload requests or is limited to."}
	info := metrics.Gauge{Name: "kontiner_instance_info", Help: "One series per instance, with its worker, revision, and phase; the value is 1."}
	cpu := metrics.Gauge{Name: "kontiner_instance_cpu_cores", Help: "CPU cores an instance used over its worker's last report interval."}
	mem := metrics.Gauge{Name: "kontiner_instance_memory_bytes", Help: "Memory an instance used at its worker's last report."}

	type key struct{ box, workload string }
	running, readyN := map[key]int{}, map[key]int{}
	for _, a := range s.all {
		st := trusted(a, s.nodes)
		phase := "Pending"
		switch {
		case st != nil && a.Stop && !st.Phase.Terminal():
			phase = "Stopping"
		case st != nil:
			phase = string(st.Phase)
		case a.Stop:
			phase = "Stopping"
		}
		labels := map[string]string{"box": a.Box, "workload": a.Workload, "instance_id": a.InstanceID}
		info.Samples = append(info.Samples, metrics.Sample{Value: 1, Labels: map[string]string{
			"box": a.Box, "workload": a.Workload, "instance_id": a.InstanceID, "worker": a.Node,
			"revision": strconv.FormatInt(a.RevisionNum, 10), "phase": phase}})
		if a.Stop || st == nil {
			continue
		}
		if st.Phase == instance.PhaseRunning || st.Phase == instance.PhaseReady {
			running[key{a.Box, a.Workload}]++
		}
		if ready(a, s.nodes) {
			readyN[key{a.Box, a.Workload}]++
		}
		if st.CPUCores != nil {
			cpu.Samples = append(cpu.Samples, metrics.Sample{Labels: labels, Value: *st.CPUCores})
		}
		if st.MemoryBytes != nil {
			mem.Samples = append(mem.Samples, metrics.Sample{Labels: labels, Value: float64(*st.MemoryBytes)})
		}
	}
	for _, rec := range s.boxes {
		revision.Samples = append(revision.Samples, metrics.Sample{
			Labels: map[string]string{"box": rec.Name, "state": "desired"}, Value: float64(rec.Revision)})
		if bs, err := m.BoxState(rec.Name); err == nil && bs.LastSucceededRevision > 0 {
			revision.Samples = append(revision.Samples, metrics.Sample{
				Labels: map[string]string{"box": rec.Name, "state": "succeeded"}, Value: float64(bs.LastSucceededRevision)})
		}
		for _, w := range rec.Bundle.Workloads {
			k := key{rec.Name, w.Name}
			for _, c := range []struct {
				state string
				n     int
			}{{"desired", w.Spec.Replicas}, {"running", running[k]}, {"ready", readyN[k]}} {
				replicas.Samples = append(replicas.Samples, metrics.Sample{
					Labels: map[string]string{"box": rec.Name, "workload": w.Name, "state": c.state}, Value: float64(c.n)})
			}
			add := func(resource, bound, q string) {
				var v float64
				switch resource {
				case "cpu":
					n, err := quantity.ParseCPUMillis(q)
					if err != nil || n <= 0 {
						return
					}
					v = float64(n) / 1000
				default:
					n, err := quantity.ParseMemoryBytes(q)
					if err != nil || n <= 0 {
						return
					}
					v = float64(n)
				}
				resources.Samples = append(resources.Samples, metrics.Sample{Value: v, Labels: map[string]string{
					"box": rec.Name, "workload": w.Name, "resource": resource, "bound": bound}})
			}
			r := w.Spec.Resources
			add("cpu", "request", r.Requests.CPU)
			add("cpu", "limit", r.Limits.CPU)
			add("memory", "request", r.Requests.Memory)
			add("memory", "limit", r.Limits.Memory)
		}
	}
	return []metrics.Gauge{revision, replicas, resources, info, cpu, mem}, nil
}
