package worker

import (
	"context"
	"fmt"
	"io"

	"github.com/savana-id/kontiner/internal/preflight"
)

// Agent is a bootstrapped worker ready to run.
type Agent struct {
	Config Config
	Layout Layout
	State  State
}

// Bootstrap provisions the worker: it runs preflight, prepares the data
// directory, and loads or initializes the worker identity. It refuses to
// start when preflight reports any failure. The preflight results are always
// returned so the caller can report them, even on error.
func Bootstrap(p preflight.Prober, cfg Config) (*Agent, []preflight.Result, error) {
	results := preflight.Run(p, cfg.DataDir)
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
	fmt.Fprintf(log, "worker agent ready: node=%s standalone=%t data-dir=%s\n",
		a.State.NodeID, a.State.Standalone, a.Config.DataDir)
	<-ctx.Done()
	fmt.Fprintln(log, "worker agent stopping")
	return nil
}
