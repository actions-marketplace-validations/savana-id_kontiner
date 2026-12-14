package agent

import (
	"context"
	"sync"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
)

// UnavailableExecutor is used when this agent cannot run containers: every
// assigned instance is reported Failed with Reason, so a rollout fails with a
// clear cause instead of waiting for its deadline. Nothing is started, so
// stopping is immediate and no volume is ever mounted.
type UnavailableExecutor struct {
	Reason string
	mu     sync.Mutex
	inst   map[string]ExecStatus
}

// NewUnavailableExecutor returns an executor that refuses every instance.
func NewUnavailableExecutor(reason string) *UnavailableExecutor {
	return &UnavailableExecutor{Reason: reason, inst: map[string]ExecStatus{}}
}

func (u *UnavailableExecutor) Start(_ context.Context, a master.Assignment) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.inst[a.InstanceID]; !ok {
		u.inst[a.InstanceID] = ExecStatus{InstanceID: a.InstanceID, Phase: instance.PhaseFailed, Reason: u.Reason, VolumesUnmounted: true}
	}
	return nil
}

func (u *UnavailableExecutor) Stop(context.Context, string) error { return nil }

func (u *UnavailableExecutor) Forget(id string) {
	u.mu.Lock()
	delete(u.inst, id)
	u.mu.Unlock()
}

func (u *UnavailableExecutor) Instances() []ExecStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]ExecStatus, 0, len(u.inst))
	for _, st := range u.inst {
		out = append(out, st)
	}
	return out
}
