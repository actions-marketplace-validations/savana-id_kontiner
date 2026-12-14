package agent

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
)

// Executor runs instances on this node. Start and Stop must be idempotent
// and return quickly; progress shows up in Instances.
type Executor interface {
	// Start begins running an assigned instance. Calling it again for a known
	// instance does nothing: a failed instance is not restarted in place (the
	// master places a replacement).
	Start(ctx context.Context, a master.Assignment) error
	// Stop stops the instance and releases its volumes.
	Stop(ctx context.Context, instanceID string) error
	// Forget drops a stopped instance the master no longer lists.
	Forget(instanceID string)
	// Instances returns the state of every instance this executor knows.
	Instances() []ExecStatus
}

// ExecStatus is the local state of one instance.
type ExecStatus struct {
	InstanceID       string
	Phase            instance.Phase
	Ready            bool
	Reason           string
	Exit             *instance.ExitStatus
	VolumesUnmounted bool
}

// MasterAPI is the part of the master API the sync loop uses (Master
// implements it over mTLS).
type MasterAPI interface {
	ReportStatus(ctx context.Context, r api.StatusReport) error
	Assignments(ctx context.Context) (api.AssignmentList, error)
	ReportInstances(ctx context.Context, r api.InstanceReport) (api.InstanceReportResult, error)
}

// Syncer keeps this node in step with the master: heartbeat, assignments,
// instance statuses. While the master is unreachable, running instances
// keep running; when the master says the node is fenced, every instance is
// stopped (the master may already have replaced them elsewhere).
type Syncer struct {
	API      MasterAPI
	Exec     Executor
	Version  string
	Address  string
	Disk     func() (free int64, pressure bool)
	Log      io.Writer
	Interval time.Duration
	// Moves, when set, cleans up interrupted volume moves after each
	// accepted instance report.
	Moves *MoveCleanup

	epoch uint64
	// cpEpoch is the control-plane epoch of the latest assignment list.
	cpEpoch int64
	listed  bool // an assignment list was received
	fenced  bool
}

// Run syncs every Interval until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) error {
	if s.Interval <= 0 {
		s.Interval = 2 * time.Second
	}
	t := time.NewTicker(s.Interval)
	defer t.Stop()
	last := "\x00" // log the first round, success or not
	for {
		msg := ""
		if err := s.Sync(ctx); err != nil {
			msg = err.Error()
		}
		if msg != last { // log changes, not every tick
			if msg == "" {
				fmt.Fprintln(s.Log, "worker: in sync with master")
			} else {
				fmt.Fprintln(s.Log, "worker:", msg)
			}
			last = msg
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Sync performs one round.
func (s *Syncer) Sync(ctx context.Context) error {
	free, pressure := int64(0), false
	if s.Disk != nil {
		free, pressure = s.Disk()
	}
	err := s.API.ReportStatus(ctx, api.StatusReport{
		FenceEpoch: s.epoch, ControlPlaneEpoch: s.cpEpoch, AgentVersion: s.Version, Address: s.Address,
		FreeDiskBytes: free, DiskPressure: pressure,
	})
	// A stale control-plane epoch (the master's state was restored): the
	// assignment list below carries the new one; resync from it.
	if err != nil && !Fenced(err) && !StaleEpoch(err) {
		return fmt.Errorf("status report: %w", err)
	}
	list, err := s.API.Assignments(ctx)
	if Fenced(err) {
		return s.fence(ctx)
	}
	if err != nil {
		return fmt.Errorf("assignments: %w", err)
	}
	s.fenced = false
	if s.listed && list.ControlPlaneEpoch != s.cpEpoch && s.Log != nil {
		fmt.Fprintf(s.Log, "worker: control plane restored (epoch %d -> %d): reconciling to its assignments\n", s.cpEpoch, list.ControlPlaneEpoch)
	}
	s.epoch, s.cpEpoch, s.listed = list.FenceEpoch, list.ControlPlaneEpoch, true

	listed := map[string]master.Assignment{}
	var errs []string
	for _, a := range list.Items {
		listed[a.InstanceID] = a
		if a.Stop {
			if err := s.Exec.Stop(ctx, a.InstanceID); err != nil {
				errs = append(errs, fmt.Sprintf("stop %s: %v", a.InstanceID, err))
			}
			continue
		}
		if err := s.Exec.Start(ctx, a); err != nil {
			errs = append(errs, fmt.Sprintf("start %s: %v", a.InstanceID, err))
		}
	}
	// Instances the master no longer lists: stop, then forget once stopped.
	for _, st := range s.Exec.Instances() {
		if _, ok := listed[st.InstanceID]; ok {
			continue
		}
		if st.Phase.Terminal() {
			s.Exec.Forget(st.InstanceID)
		} else if err := s.Exec.Stop(ctx, st.InstanceID); err != nil {
			errs = append(errs, fmt.Sprintf("stop unlisted %s: %v", st.InstanceID, err))
		}
	}

	report := api.InstanceReport{FenceEpoch: s.epoch, ControlPlaneEpoch: s.cpEpoch, Instances: s.statuses(list.Items)}
	res, err := s.API.ReportInstances(ctx, report)
	if Fenced(err) {
		return s.fence(ctx)
	}
	if err != nil {
		errs = append(errs, fmt.Sprintf("instance report: %v", err))
	} else {
		// Only in step with the master: its records decide what is deleted.
		errs = append(errs, s.cleanupMoves(ctx)...)
	}
	for _, r := range res.Rejected {
		if err := s.Exec.Stop(ctx, r.InstanceID); err != nil {
			errs = append(errs, fmt.Sprintf("stop rejected %s: %v", r.InstanceID, err))
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("%d problem(s): %v", len(errs), errs)
	}
	return nil
}

func (s *Syncer) statuses(items []master.Assignment) []master.InstanceStatus {
	local := map[string]ExecStatus{}
	for _, st := range s.Exec.Instances() {
		local[st.InstanceID] = st
	}
	out := make([]master.InstanceStatus, 0, len(items))
	for _, a := range items {
		st, ok := local[a.InstanceID]
		if !ok {
			st = ExecStatus{InstanceID: a.InstanceID, Phase: instance.PhasePending}
			if a.Stop {
				// Never started here: nothing runs and nothing is mounted.
				st.Phase, st.VolumesUnmounted = instance.PhaseStopped, true
			}
		}
		out = append(out, master.InstanceStatus{
			InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration, FenceEpoch: s.epoch,
			Phase: st.Phase, Ready: st.Ready, Reason: st.Reason, Exit: st.Exit, VolumesUnmounted: st.VolumesUnmounted,
		})
	}
	return out
}

// fence stops every local instance: the master has taken this node's work
// away and may run it elsewhere.
func (s *Syncer) fence(ctx context.Context) error {
	if !s.fenced {
		fmt.Fprintln(s.Log, "worker: node is fenced by the master; stopping all instances")
		s.fenced = true
	}
	var errs []string
	for _, st := range s.Exec.Instances() {
		if !st.Phase.Terminal() {
			if err := s.Exec.Stop(ctx, st.InstanceID); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("fenced; stopping instances failed: %v", errs)
	}
	return fmt.Errorf("node is fenced; all instances stopped, waiting for an operator to unfence it")
}
