// Package hpa decides replica counts for stateless workloads from CPU usage
// relative to CPU request (DESIGN.md, mode `horizontal`).
//
// Rule: utilization = total CPU used / total CPU requested over ready replicas
// with a complete sample. desired = ceil(current * utilization / target),
// clamped to [min, max]. Within the tolerance band the count is left alone.
//
// Scale-up acts immediately, but conservatively: replicas without a sample or
// not ready count as 0% usage, so a missing sample can never cause a scale-up
// on its own. Scale-down is deferred while samples are missing, a rollout is in
// progress, or a replica is not ready; otherwise it uses the highest
// recommendation within the stabilization window and waits out the cooldown
// after the previous scale event. Bounds changes apply at once.
package hpa

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// Defaults.
const (
	DefaultTolerance       = 0.1
	DefaultStabilization   = 5 * time.Minute
	DefaultScaleDownCooldn = 3 * time.Minute
)

// ErrStateful: horizontal scaling is only for stateless workloads.
var ErrStateful = errors.New("hpa: horizontal scaling requires a stateless workload (no volumes)")

// Spec is a workload's horizontal scaling configuration.
type Spec struct {
	MinReplicas          int
	MaxReplicas          int
	TargetCPUUtilization float64       // fraction of CPU request, e.g. 0.7
	Tolerance            float64       // 0 => DefaultTolerance
	Stabilization        time.Duration // scale-down window; 0 => default
	ScaleDownCooldown    time.Duration // 0 => default
}

// Validate checks the spec for a workload with the given number of volumes.
func (s Spec) Validate(volumes int) error {
	if volumes > 0 {
		return ErrStateful
	}
	if s.MinReplicas < 1 {
		return fmt.Errorf("hpa: minReplicas must be at least 1, got %d", s.MinReplicas)
	}
	if s.MaxReplicas < s.MinReplicas {
		return fmt.Errorf("hpa: maxReplicas %d below minReplicas %d", s.MaxReplicas, s.MinReplicas)
	}
	if !(s.TargetCPUUtilization > 0 && s.TargetCPUUtilization <= 10) {
		return fmt.Errorf("hpa: targetCPUUtilization must be in (0, 10], got %v", s.TargetCPUUtilization)
	}
	if s.Tolerance < 0 || s.Tolerance >= 1 {
		return fmt.Errorf("hpa: tolerance must be in [0, 1), got %v", s.Tolerance)
	}
	if s.Stabilization < 0 || s.ScaleDownCooldown < 0 {
		return errors.New("hpa: durations must not be negative")
	}
	return nil
}

func (s Spec) withDefaults() Spec {
	if s.Tolerance == 0 {
		s.Tolerance = DefaultTolerance
	}
	if s.Stabilization == 0 {
		s.Stabilization = DefaultStabilization
	}
	if s.ScaleDownCooldown == 0 {
		s.ScaleDownCooldown = DefaultScaleDownCooldn
	}
	return s
}

// Replica is one observed instance of the workload.
type Replica struct {
	InstanceID string
	Ready      bool
	HasSample  bool    // a complete CPU rate sample exists
	UsedCores  float64 // CPU cores used over the last interval
}

// Input is the observed state for one evaluation.
type Input struct {
	Now               time.Time
	Current           int     // replica count currently desired by the workload
	RequestCores      float64 // CPU request per replica
	Replicas          []Replica
	RolloutInProgress bool
	Placed            int // replicas the scheduler could place; rest is pending capacity
}

// Decision is the result of one evaluation.
type Decision struct {
	Desired     int
	Utilization float64 // used/request over complete samples
	HasSample   bool
	Pending     int // desired replicas that could not be placed
	Reason      string
}

type recommendation struct {
	at      time.Time
	desired int
}

type state struct {
	recs      []recommendation
	lastScale time.Time
	status    Status
}

// Status is the latest evaluation of a workload, for metrics.
type Status struct {
	Workload    string
	Target      float64
	Utilization float64
	HasSample   bool
	Current     int
	Desired     int
	Pending     int
}

// Autoscaler evaluates workloads and keeps the per-workload history needed for
// stabilization and cooldown. Safe for concurrent use.
type Autoscaler struct {
	mu    sync.Mutex
	state map[string]*state
}

// New returns an empty Autoscaler.
func New() *Autoscaler { return &Autoscaler{state: map[string]*state{}} }

// Evaluate returns the replica count the workload should have. The caller
// applies Desired when it differs from in.Current; the Autoscaler records that
// moment as the last scale event.
func (a *Autoscaler) Evaluate(workload string, spec Spec, in Input) (Decision, error) {
	if err := spec.Validate(0); err != nil {
		return Decision{}, err
	}
	if in.RequestCores <= 0 {
		return Decision{}, errors.New("hpa: CPU request must be positive")
	}
	spec = spec.withDefaults()

	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.state[workload]
	if st == nil {
		st = &state{}
		a.state[workload] = st
	}

	d := decide(spec, in, st)
	d.Pending = max(0, d.Desired-in.Placed)
	if d.Desired != in.Current {
		st.lastScale = in.Now
	}
	st.status = Status{
		Workload: workload, Target: spec.TargetCPUUtilization, Utilization: d.Utilization,
		HasSample: d.HasSample, Current: in.Current, Desired: d.Desired, Pending: d.Pending,
	}
	return d, nil
}

func clamp(n, lo, hi int) int { return max(lo, min(hi, n)) }

func decide(spec Spec, in Input, st *state) Decision {
	// Bounds are operator intent: apply them without waiting.
	if bounded := clamp(in.Current, spec.MinReplicas, spec.MaxReplicas); bounded != in.Current {
		st.recs = nil
		return Decision{Desired: bounded, Reason: "outside min/max bounds"}
	}

	var used float64
	complete, allReady := 0, len(in.Replicas) >= in.Current
	for _, r := range in.Replicas {
		if !r.Ready {
			allReady = false
			continue
		}
		if r.HasSample {
			used += r.UsedCores
			complete++
		}
	}
	keep := Decision{Desired: in.Current}
	if complete == 0 {
		keep.Reason = "no CPU samples from ready replicas"
		return keep
	}
	util := used / (float64(complete) * in.RequestCores)
	keep.Utilization, keep.HasSample = util, true

	ratio := util / spec.TargetCPUUtilization
	if math.Abs(ratio-1) <= spec.Tolerance {
		st.recs = append(pruned(st.recs, in.Now, spec.Stabilization), recommendation{in.Now, in.Current})
		keep.Reason = "within tolerance"
		return keep
	}
	raw := clamp(int(math.Ceil(float64(in.Current)*ratio-1e-9)), spec.MinReplicas, spec.MaxReplicas)
	missing := complete < in.Current || !allReady

	if raw > in.Current {
		// Conservative: replicas without a complete sample count as idle.
		consUtil := used / (float64(max(in.Current, complete)) * in.RequestCores)
		up := clamp(int(math.Ceil(float64(in.Current)*consUtil/spec.TargetCPUUtilization-1e-9)), spec.MinReplicas, spec.MaxReplicas)
		if missing && up <= in.Current {
			keep.Reason = "scale-up not confirmed: replicas without samples count as idle"
			return keep
		}
		if missing {
			raw = up
		}
		st.recs = append(pruned(st.recs, in.Now, spec.Stabilization), recommendation{in.Now, raw})
		return Decision{Desired: raw, Utilization: util, HasSample: true, Reason: "CPU above target"}
	}
	if raw == in.Current {
		st.recs = append(pruned(st.recs, in.Now, spec.Stabilization), recommendation{in.Now, raw})
		keep.Reason = "rounding keeps current count"
		return keep
	}

	// Scale-down.
	switch {
	case in.RolloutInProgress:
		keep.Reason = "scale-down deferred: rollout in progress"
		return keep
	case missing:
		keep.Reason = "scale-down deferred: replica not ready or sample missing"
		return keep
	}
	st.recs = append(pruned(st.recs, in.Now, spec.Stabilization), recommendation{in.Now, raw})
	if !st.lastScale.IsZero() && in.Now.Sub(st.lastScale) < spec.ScaleDownCooldown {
		keep.Reason = "scale-down deferred: cooldown after last scale"
		return keep
	}
	stable := raw
	for _, r := range st.recs {
		stable = max(stable, r.desired)
	}
	if stable >= in.Current {
		keep.Reason = "scale-down deferred: stabilization window"
		return keep
	}
	return Decision{Desired: stable, Utilization: util, HasSample: true, Reason: "CPU below target"}
}

func pruned(recs []recommendation, now time.Time, window time.Duration) []recommendation {
	out := recs[:0]
	for _, r := range recs {
		if now.Sub(r.at) < window {
			out = append(out, r)
		}
	}
	return out
}

// Forget drops a workload's history (deleted or switched to another mode).
func (a *Autoscaler) Forget(workload string) {
	a.mu.Lock()
	delete(a.state, workload)
	a.mu.Unlock()
}

// Statuses returns the latest evaluation per workload, sorted by name.
func (a *Autoscaler) Statuses() []Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Status, 0, len(a.state))
	for _, st := range a.state {
		if st.status.Workload != "" {
			out = append(out, st.status)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Workload < out[j].Workload })
	return out
}
