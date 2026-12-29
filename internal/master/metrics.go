package master

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/metrics"
	"github.com/savana-id/kontiner/internal/operation"
)

// MetricsHandler exposes observations from the master and Prometheus target
// discovery. The control-plane HTTP server mounts these routes behind its
// existing authentication boundary.
func (m *Master) MetricsHandler(targets []metrics.Target) (http.Handler, error) {
	discovery, err := metrics.Discovery(targets)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", metrics.Handler(m.collectMetrics))
	mux.Handle("/api/v1/metrics/targets", discovery)
	return mux, nil
}

func (m *Master) collectMetrics(_ context.Context) ([]metrics.Gauge, error) {
	nodes, err := m.Nodes.List()
	if err != nil {
		return nil, err
	}
	ops, err := m.Operations.List()
	if err != nil {
		return nil, err
	}
	schedulable := metrics.Gauge{Name: "kontiner_scheduler_node_schedulable", Help: "Whether a registered worker can accept new placements."}
	disk := metrics.Gauge{Name: "kontiner_worker_reported_disk_free_bytes", Help: "Free disk bytes last reported by a registered worker."}
	pressure := metrics.Gauge{Name: "kontiner_worker_disk_pressure", Help: "1 when a worker reports disk pressure and takes no new placement."}
	heartbeats := metrics.Gauge{Name: "kontiner_worker_last_heartbeat_timestamp_seconds", Help: "Unix timestamp of the last worker heartbeat."}
	for _, n := range nodes {
		labels := map[string]string{"worker": n.Name}
		var eligible float64
		if n.Schedulable() {
			eligible = 1
		}
		schedulable.Samples = append(schedulable.Samples, metrics.Sample{Labels: labels, Value: eligible})
		if !n.LastHeartbeat.IsZero() {
			disk.Samples = append(disk.Samples, metrics.Sample{Labels: labels, Value: float64(n.FreeDiskBytes)})
			var p float64
			if n.DiskPressure {
				p = 1
			}
			pressure.Samples = append(pressure.Samples, metrics.Sample{Labels: labels, Value: p})
			heartbeats.Samples = append(heartbeats.Samples, metrics.Sample{Labels: labels, Value: float64(n.LastHeartbeat.Unix())})
		}
	}

	totals, moves := make(map[operation.Phase]float64), make(map[operation.Phase]float64)
	for _, op := range ops {
		totals[op.Phase]++
		if op.Type == MoveOperation || op.Type == OpMigrate && len(op.Also) > 0 {
			moves[op.Phase]++
		}
	}
	operations := metrics.Gauge{Name: "kontiner_operations", Help: "Number of retained operations by phase."}
	volumeMoves := metrics.Gauge{Name: "kontiner_volume_moves", Help: "Number of retained volume moves by phase."}
	for _, phase := range []operation.Phase{operation.Pending, operation.Running, operation.Succeeded, operation.Failed, operation.Aborting, operation.Aborted} {
		labels := map[string]string{"phase": string(phase)}
		operations.Samples = append(operations.Samples, metrics.Sample{Labels: labels, Value: totals[phase]})
		volumeMoves.Samples = append(volumeMoves.Samples, metrics.Sample{Labels: labels, Value: moves[phase]})
	}
	workloads, err := m.workloadGauges()
	if err != nil {
		return nil, err
	}
	out := []metrics.Gauge{schedulable, disk, pressure, heartbeats, operations, volumeMoves}
	out = append(out, hostGauges(nodes, time.Now())...)
	out = append(out, m.hpaGauges()...)
	out = append(out, m.verticalGauges()...)
	return append(out, workloads...), nil
}

func (m *Master) hpaGauges() []metrics.Gauge {
	util := metrics.Gauge{Name: "kontiner_hpa_cpu_utilization_ratio", Help: "CPU used relative to CPU request over ready, sampled replicas."}
	target := metrics.Gauge{Name: "kontiner_hpa_target_cpu_utilization_ratio", Help: "HPA target CPU utilization relative to request."}
	replicas := metrics.Gauge{Name: "kontiner_hpa_replicas", Help: "Replica count currently set and desired by the HPA."}
	pending := metrics.Gauge{Name: "kontiner_hpa_pending_replicas", Help: "Desired replicas the scheduler could not place (pending capacity)."}
	if m.Autoscaler == nil {
		return []metrics.Gauge{util, target, replicas, pending}
	}
	for _, s := range m.Autoscaler.Statuses() {
		w := map[string]string{"workload": s.Workload}
		if s.HasSample {
			util.Samples = append(util.Samples, metrics.Sample{Labels: w, Value: s.Utilization})
		}
		target.Samples = append(target.Samples, metrics.Sample{Labels: w, Value: s.Target})
		replicas.Samples = append(replicas.Samples,
			metrics.Sample{Labels: map[string]string{"workload": s.Workload, "state": "current"}, Value: float64(s.Current)},
			metrics.Sample{Labels: map[string]string{"workload": s.Workload, "state": "desired"}, Value: float64(s.Desired)})
		pending.Samples = append(pending.Samples, metrics.Sample{Labels: w, Value: float64(s.Pending)})
	}
	return []metrics.Gauge{util, target, replicas, pending}
}

// verticalGauges exposes current and recommended resources side by side.
// Unlimited limits (0) are omitted. Recommended series appear only once the
// recommender has enough data.
func (m *Master) verticalGauges() []metrics.Gauge {
	cpu := metrics.Gauge{Name: "kontiner_vertical_cpu_cores", Help: "Per-replica CPU request/limit: current and recommended."}
	mem := metrics.Gauge{Name: "kontiner_vertical_memory_bytes", Help: "Per-replica memory request/limit: current and recommended."}
	change := metrics.Gauge{Name: "kontiner_vertical_resize_recommended", Help: "1 when the recommendation differs enough from current resources to resize."}
	if m.Vertical == nil {
		return []metrics.Gauge{cpu, mem, change}
	}
	add := func(g *metrics.Gauge, workload, bound, source string, v float64) {
		if v > 0 {
			g.Samples = append(g.Samples, metrics.Sample{
				Labels: map[string]string{"workload": workload, "bound": bound, "source": source}, Value: v})
		}
	}
	for _, s := range m.Vertical.Statuses() {
		add(&cpu, s.Workload, "request", "current", float64(s.Current.Requests.CPUMillis)/1000)
		add(&cpu, s.Workload, "limit", "current", float64(s.Current.Limits.CPUMillis)/1000)
		add(&mem, s.Workload, "request", "current", float64(s.Current.Requests.MemBytes))
		add(&mem, s.Workload, "limit", "current", float64(s.Current.Limits.MemBytes))
		if !s.Sufficient {
			continue
		}
		add(&cpu, s.Workload, "request", "recommended", float64(s.Requests.CPUMillis)/1000)
		add(&cpu, s.Workload, "limit", "recommended", float64(s.Limits.CPUMillis)/1000)
		add(&mem, s.Workload, "request", "recommended", float64(s.Requests.MemBytes))
		add(&mem, s.Workload, "limit", "recommended", float64(s.Limits.MemBytes))
		var v float64
		if s.Change {
			v = 1
		}
		change.Samples = append(change.Samples, metrics.Sample{Labels: map[string]string{"workload": s.Workload}, Value: v})
	}
	return []metrics.Gauge{cpu, mem, change}
}

// hostGauges are what each worker's whole host and its volumes use and have. A worker that
// is silent, or does not measure, has no sample: its last values would look
// current.
func hostGauges(nodes []cluster.Node, now time.Time) []metrics.Gauge {
	cpu := metrics.Gauge{Name: "kontiner_worker_host_cpu_used_cores", Help: "CPU cores in use on the worker's whole host."}
	memory := metrics.Gauge{Name: "kontiner_worker_host_memory_used_bytes", Help: "Memory in use on the worker's whole host, without what the kernel can free."}
	cpus := metrics.Gauge{Name: "kontiner_worker_host_cpu_cores", Help: "CPU cores of the worker's host."}
	memoryTotal := metrics.Gauge{Name: "kontiner_worker_host_memory_bytes", Help: "Memory of the worker's host."}
	disk := metrics.Gauge{Name: "kontiner_worker_disk_size_bytes", Help: "Size of the filesystem that kontiner_worker_reported_disk_free_bytes is of."}
	volumeUsed := metrics.Gauge{Name: "kontiner_volume_used_bytes", Help: "What each volume uses, where the worker's filesystem has quotas on."}
	volumeLimit := metrics.Gauge{Name: "kontiner_volume_limit_bytes", Help: "The quota limit of each volume that has one."}
	for _, n := range nodes {
		if now.Sub(n.LastHeartbeat) > HeartbeatGrace {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(n.VolumeUsage)) {
			labels := map[string]string{"worker": n.Name, "volume": name}
			if b := n.VolumeUsage[name].UsedBytes; b != nil {
				volumeUsed.Samples = append(volumeUsed.Samples, metrics.Sample{Labels: labels, Value: float64(*b)})
			}
			if b := n.VolumeUsage[name].LimitBytes; b != nil {
				volumeLimit.Samples = append(volumeLimit.Samples, metrics.Sample{Labels: labels, Value: float64(*b)})
			}
		}
		u := n.Usage
		if u == nil {
			continue
		}
		add := func(g *metrics.Gauge, v float64) {
			g.Samples = append(g.Samples, metrics.Sample{Labels: map[string]string{"worker": n.Name}, Value: v})
		}
		if u.CPUCores != nil {
			add(&cpu, *u.CPUCores)
		}
		if u.MemoryBytes != nil {
			add(&memory, float64(*u.MemoryBytes))
		}
		add(&cpus, float64(u.Capacity.CPUMillis)/1000)
		add(&memoryTotal, float64(u.Capacity.MemBytes))
		if u.DiskBytes > 0 {
			add(&disk, float64(u.DiskBytes))
		}
	}
	return []metrics.Gauge{cpu, memory, cpus, memoryTotal, disk, volumeUsed, volumeLimit}
}
