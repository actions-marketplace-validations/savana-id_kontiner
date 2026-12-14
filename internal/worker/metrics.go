package worker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cgroupstat"
	"github.com/savana-id/kontiner/internal/metrics"
	"github.com/savana-id/kontiner/internal/volume"
)

// MetricsHandler serves actual agent and volume state, including in standalone mode.
func (a *Agent) MetricsHandler() http.Handler {
	return metrics.Handler(func(ctx context.Context) ([]metrics.Gauge, error) {
		name := a.State.NodeName
		if name == "" {
			name = a.State.NodeID
		}
		labels := map[string]string{"worker": name}
		agent := metrics.Gauge{Name: "kontiner_agent_up", Help: "Whether the worker agent is serving metrics.",
			Samples: []metrics.Sample{{Labels: labels, Value: 1}}}
		cpus := metrics.Gauge{Name: "kontiner_agent_available_logical_cpus", Help: "Logical CPUs available to the worker agent process.",
			Samples: []metrics.Sample{{Labels: labels, Value: float64(runtime.NumCPU())}}}
		generations := metrics.Gauge{Name: "kontiner_volume_generation", Help: "Local named volume ownership generation."}
		volumes := volume.NewStore(a.Layout.Volumes, nil)
		items, err := volumes.List()
		if err != nil {
			return nil, err
		}
		for _, v := range items {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			generations.Samples = append(generations.Samples, metrics.Sample{
				Labels: map[string]string{"worker": name, "volume": v.Name}, Value: float64(v.Generation),
			})
		}
		cpu, memory := a.containerUsage(name)
		return []metrics.Gauge{agent, cpus, generations, cpu, memory, a.certExpiry(name)}, nil
	})
}

// containerUsage reads each running instance's cgroup. CPU is exported as the
// raw cumulative counter (Prometheus computes the rate); an instance whose
// cgroup vanished between listing and reading is skipped, and an unreadable
// cgroup is skipped rather than failing the whole scrape.
func (a *Agent) containerUsage(worker string) (cpu, memory metrics.Gauge) {
	cpu = metrics.Gauge{Name: "kontiner_container_cpu_usage_seconds_total", Type: "counter",
		Help: "Cumulative CPU time consumed by an instance cgroup."}
	memory = metrics.Gauge{Name: "kontiner_container_memory_bytes",
		Help: "Current memory use of an instance cgroup."}
	if a.Instances == nil {
		return cpu, memory
	}
	now := time.Now()
	for _, inst := range a.Instances() {
		st, err := cgroupstat.Read(inst.CgroupDir, now)
		if err != nil {
			continue
		}
		labels := map[string]string{"worker": worker, "workload": inst.Workload, "instance": inst.ID}
		cpu.Samples = append(cpu.Samples, metrics.Sample{Labels: labels, Value: float64(st.CPUUsageUsec) / 1e6})
		if st.HasMemoryStats {
			memory.Samples = append(memory.Samples, metrics.Sample{Labels: labels, Value: float64(st.MemoryCurrent)})
		}
	}
	return cpu, memory
}

func (a *Agent) serveMetrics(ctx context.Context, listener net.Listener) error {
	server := &http.Server{
		Handler: a.MetricsHandler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second,
	}
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(listener)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err := server.Shutdown(shutdown)
		if err != nil {
			_ = server.Close()
		}
		serveErr := <-done
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(err, serveErr)
	}
}

// certExpiry reports when the worker's current client certificate expires.
// A worker without an identity yet (standalone) reports no sample.
func (a *Agent) certExpiry(worker string) metrics.Gauge {
	g := metrics.Gauge{Name: "kontiner_worker_certificate_expiry_timestamp_seconds",
		Help: "Unix time when the worker's current client certificate expires."}
	certPEM, err := os.ReadFile(filepath.Join(IdentityDir(a.Config.DataDir), "worker.crt"))
	if err != nil {
		return g
	}
	if _, notAfter, err := ca.NeedsRenewal(certPEM, time.Now()); err == nil {
		g.Samples = []metrics.Sample{{Labels: map[string]string{"worker": worker}, Value: float64(notAfter.Unix())}}
	}
	return g
}
