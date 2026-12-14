package hpa

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var t0 = time.Unix(1_000_000, 0)

func spec() Spec {
	return Spec{MinReplicas: 1, MaxReplicas: 10, TargetCPUUtilization: 0.5,
		Stabilization: 5 * time.Minute, ScaleDownCooldown: 3 * time.Minute}
}

// replicas builds n ready, sampled replicas each using `cores`.
func replicas(n int, cores float64) []Replica {
	out := make([]Replica, n)
	for i := range out {
		out[i] = Replica{InstanceID: string(rune('a' + i)), Ready: true, HasSample: true, UsedCores: cores}
	}
	return out
}

func eval(t *testing.T, a *Autoscaler, s Spec, in Input) Decision {
	t.Helper()
	if in.Placed == 0 {
		in.Placed = 100
	}
	d, err := a.Evaluate("web", s, in)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestValidate(t *testing.T) {
	if err := spec().Validate(1); !errors.Is(err, ErrStateful) {
		t.Errorf("stateful workload: err = %v", err)
	}
	bad := []Spec{
		{MinReplicas: 0, MaxReplicas: 3, TargetCPUUtilization: 0.5},
		{MinReplicas: 3, MaxReplicas: 2, TargetCPUUtilization: 0.5},
		{MinReplicas: 1, MaxReplicas: 2, TargetCPUUtilization: 0},
		{MinReplicas: 1, MaxReplicas: 2, TargetCPUUtilization: 0.5, Tolerance: 1},
		{MinReplicas: 1, MaxReplicas: 2, TargetCPUUtilization: 0.5, Stabilization: -1},
	}
	for i, s := range bad {
		if s.Validate(0) == nil {
			t.Errorf("case %d accepted: %+v", i, s)
		}
	}
	if err := spec().Validate(0); err != nil {
		t.Errorf("valid spec rejected: %v", err)
	}
}

// Design formula: ceil(current * utilization / target).
func TestScaleUpFormula(t *testing.T) {
	a := New()
	// 2 replicas, request 1 core, each uses 0.9 → util 0.9, target 0.5 → ceil(2*1.8)=4.
	d := eval(t, a, spec(), Input{Now: t0, Current: 2, RequestCores: 1, Replicas: replicas(2, 0.9)})
	if d.Desired != 4 || !d.HasSample || d.Utilization < 0.899 || d.Utilization > 0.901 {
		t.Errorf("decision = %+v, want desired 4 util 0.9", d)
	}
}

func TestClampedToMax(t *testing.T) {
	s := spec()
	s.MaxReplicas = 3
	d := eval(t, New(), s, Input{Now: t0, Current: 2, RequestCores: 1, Replicas: replicas(2, 5)})
	if d.Desired != 3 {
		t.Errorf("desired = %d, want max 3", d.Desired)
	}
}

func TestWithinToleranceHolds(t *testing.T) {
	// util 0.52 vs target 0.5 → ratio 1.04, inside 10% tolerance.
	d := eval(t, New(), spec(), Input{Now: t0, Current: 4, RequestCores: 1, Replicas: replicas(4, 0.52)})
	if d.Desired != 4 || !strings.Contains(d.Reason, "tolerance") {
		t.Errorf("decision = %+v", d)
	}
}

func TestNoSamplesHolds(t *testing.T) {
	rs := replicas(2, 0)
	for i := range rs {
		rs[i].HasSample = false
	}
	d := eval(t, New(), spec(), Input{Now: t0, Current: 2, RequestCores: 1, Replicas: rs})
	if d.Desired != 2 || d.HasSample {
		t.Errorf("decision = %+v", d)
	}
}

// A missing sample must not cause a scale-up by itself: missing replicas count
// as idle.
func TestScaleUpTreatsMissingAsIdle(t *testing.T) {
	a := New()
	rs := replicas(4, 0)
	rs[0].UsedCores = 0.6 // one busy replica, three without samples
	for i := 1; i < 4; i++ {
		rs[i].HasSample = false
	}
	// Over complete samples only: util 0.6 → ceil(4*1.2)=5 (would scale up).
	// Conservative: 0.6/(4*1)=0.15 → ceil(4*0.3)=2 ≤ 4 → hold.
	d := eval(t, a, spec(), Input{Now: t0, Current: 4, RequestCores: 1, Replicas: rs})
	if d.Desired != 4 || !strings.Contains(d.Reason, "idle") {
		t.Errorf("decision = %+v, want hold", d)
	}

	// Genuinely overloaded even counting missing as idle → scale up to the
	// conservative count.
	rs[0].UsedCores = 4 // 4/(4*1)=1.0 → ceil(4*2)=8
	d = eval(t, a, spec(), Input{Now: t0, Current: 4, RequestCores: 1, Replicas: rs})
	if d.Desired != 8 {
		t.Errorf("desired = %d, want 8 (conservative)", d.Desired)
	}
}

func TestScaleDownDeferredDuringRollout(t *testing.T) {
	d := eval(t, New(), spec(), Input{Now: t0, Current: 4, RequestCores: 1, Replicas: replicas(4, 0.1), RolloutInProgress: true})
	if d.Desired != 4 || !strings.Contains(d.Reason, "rollout") {
		t.Errorf("decision = %+v", d)
	}
}

func TestScaleDownDeferredWhenNotReady(t *testing.T) {
	rs := replicas(4, 0.1)
	rs[2].Ready = false
	d := eval(t, New(), spec(), Input{Now: t0, Current: 4, RequestCores: 1, Replicas: rs})
	if d.Desired != 4 || !strings.Contains(d.Reason, "not ready") {
		t.Errorf("decision = %+v", d)
	}
	// Fewer observed replicas than desired also counts as missing.
	d = eval(t, New(), spec(), Input{Now: t0, Current: 4, RequestCores: 1, Replicas: replicas(3, 0.1)})
	if d.Desired != 4 {
		t.Errorf("scale-down with a replica missing: %+v", d)
	}
}

// After a scale-up, a load dip must not scale down until the stabilization
// window has passed the high recommendation, and not within cooldown.
func TestScaleDownStabilizationAndCooldown(t *testing.T) {
	a := New()
	s := spec()
	d := eval(t, a, s, Input{Now: t0, Current: 2, RequestCores: 1, Replicas: replicas(2, 1)}) // → 4
	if d.Desired != 4 {
		t.Fatalf("scale-up = %+v", d)
	}
	// 1 min later load drops (util 0.1 → raw ceil(4*0.2)=1): cooldown.
	d = eval(t, a, s, Input{Now: t0.Add(time.Minute), Current: 4, RequestCores: 1, Replicas: replicas(4, 0.1)})
	if d.Desired != 4 || !strings.Contains(d.Reason, "cooldown") {
		t.Fatalf("1m: %+v", d)
	}
	// 4 min: past cooldown, but the 4-replica recommendation is still in the window.
	d = eval(t, a, s, Input{Now: t0.Add(4 * time.Minute), Current: 4, RequestCores: 1, Replicas: replicas(4, 0.1)})
	if d.Desired != 4 || !strings.Contains(d.Reason, "stabilization") {
		t.Fatalf("4m: %+v", d)
	}
	// 6 min: the high recommendation aged out; low ones remain → scale down.
	d = eval(t, a, s, Input{Now: t0.Add(6 * time.Minute), Current: 4, RequestCores: 1, Replicas: replicas(4, 0.1)})
	if d.Desired != 1 {
		t.Fatalf("6m: %+v, want 1", d)
	}
}

// A brief dip between busy periods is ignored: the window keeps the max.
func TestStabilizationIgnoresBriefDip(t *testing.T) {
	a := New()
	s := spec()
	s.ScaleDownCooldown = time.Second
	busy := Input{Current: 4, RequestCores: 1, Replicas: replicas(4, 0.5)} // within tolerance → rec 4
	busy.Now = t0
	eval(t, a, s, busy)
	dip := Input{Now: t0.Add(2 * time.Minute), Current: 4, RequestCores: 1, Replicas: replicas(4, 0.1)}
	if d := eval(t, a, s, dip); d.Desired != 4 {
		t.Errorf("dip scaled down: %+v", d)
	}
}

func TestBoundsChangeAppliesImmediately(t *testing.T) {
	s := spec()
	s.MinReplicas = 3
	d := eval(t, New(), s, Input{Now: t0, Current: 1, RequestCores: 1})
	if d.Desired != 3 {
		t.Errorf("below min: %+v", d)
	}
	s = spec()
	s.MaxReplicas = 2
	d = eval(t, New(), s, Input{Now: t0, Current: 5, RequestCores: 1, RolloutInProgress: true})
	if d.Desired != 2 {
		t.Errorf("above max: %+v", d)
	}
}

func TestPendingCapacity(t *testing.T) {
	a := New()
	d, err := a.Evaluate("web", spec(), Input{Now: t0, Current: 2, RequestCores: 1, Replicas: replicas(2, 0.9), Placed: 3})
	if err != nil {
		t.Fatal(err)
	}
	if d.Desired != 4 || d.Pending != 1 {
		t.Errorf("decision = %+v, want desired 4 pending 1", d)
	}
	st := a.Statuses()
	if len(st) != 1 || st[0].Workload != "web" || st[0].Pending != 1 || st[0].Current != 2 || st[0].Desired != 4 || st[0].Target != 0.5 {
		t.Errorf("status = %+v", st)
	}
	a.Forget("web")
	if len(a.Statuses()) != 0 {
		t.Error("Forget kept status")
	}
}

func TestEvaluateRejectsBadInput(t *testing.T) {
	if _, err := New().Evaluate("web", spec(), Input{Now: t0, Current: 1}); err == nil {
		t.Error("zero CPU request accepted")
	}
	if _, err := New().Evaluate("web", Spec{}, Input{Now: t0, Current: 1, RequestCores: 1}); err == nil {
		t.Error("invalid spec accepted")
	}
}
