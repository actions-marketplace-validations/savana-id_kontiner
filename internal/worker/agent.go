package worker

import (
	"context"
	"fmt"
	"io"
	"net"

	"github.com/savana-id/kontiner/internal/preflight"
)

// Agent is a bootstrapped worker ready to run.
type Agent struct {
	Config Config
	Layout Layout
	State  State
	// OnReady is called after local startup, including binding the metrics listener.
	OnReady func() error
	// Instances lists the instances running on this worker with their cgroup
	// directory. Nil until the runtime reconciler is wired in; metrics then
	// omit container usage.
	Instances func() []RunningInstance
}

// RunningInstance identifies a running instance and its cgroup v2 directory.
type RunningInstance struct {
	ID        string
	Workload  string
	CgroupDir string
}

// Bootstrap provisions the worker: it runs preflight, prepares the data
// directory, and loads or initializes the worker identity. It refuses to
// start when preflight reports any failure. The preflight results are always
// returned so the caller can report them, even on error.
func Bootstrap(p preflight.Prober, cfg Config) (*Agent, []preflight.Result, error) {
	results := preflight.Run(p, cfg.DataDir)
	if cfg.AllowNonBtrfs {
		for i, r := range results {
			if r.Name == "btrfs" && r.Status == preflight.Fail {
				results[i].Status = preflight.Warn
				results[i].Detail += " (allowed by --allow-non-btrfs: lab/dev only; volumes, snapshots, and moves will not work)"
			}
		}
	}
	if preflight.HasFailures(results) {
		return nil, results, fmt.Errorf("preflight failed: resolve the FAIL items before starting the worker")
	}
	layout := NewLayout(cfg.DataDir)
	if err := layout.Ensure(); err != nil {
		return nil, results, fmt.Errorf("prepare data dir: %w", err)
	}
	state, err := LoadOrInitState(cfg.DataDir, cfg.NodeName, cfg.Standalone)
	if err != nil {
		return nil, results, fmt.Errorf("load worker state: %w", err)
	}
	return &Agent{Config: cfg, Layout: layout, State: state}, results, nil
}

// Run blocks, running the worker until the context is cancelled. It
// establishes the agent lifecycle — readiness and graceful stop. Reconciling
// workloads is added with the runtime, which plugs into this agent.
func (a *Agent) Run(ctx context.Context, log io.Writer) error {
	var listener net.Listener
	if a.Config.MetricsListen != "" {
		var err error
		listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", a.Config.MetricsListen)
		if err != nil {
			return fmt.Errorf("start worker metrics: %w", err)
		}
		defer listener.Close()
		fmt.Fprintf(log, "worker metrics listening on %s\n", listener.Addr())
	}
	if a.OnReady != nil {
		if err := a.OnReady(); err != nil {
			return err
		}
	}
	fmt.Fprintf(log, "worker agent ready: node=%s standalone=%t data-dir=%s\n",
		a.State.NodeID, a.State.Standalone, a.Config.DataDir)
	var err error
	if listener != nil {
		err = a.serveMetrics(ctx, listener)
	} else {
		<-ctx.Done()
	}
	fmt.Fprintln(log, "worker agent stopping")
	return err
}
