package master

import (
	"errors"
	"slices"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
)

func (l *lab) ids() []string {
	all, _, _ := l.m.assignments()
	var out []string
	for id, a := range all {
		if !a.Stop {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (l *lab) patch(body string, ifRev int64) ApplyResult {
	l.t.Helper()
	r, err := l.m.PatchWorkload("shop", "web", []byte(body), ifRev, "", "ops/sdk")
	if err != nil {
		l.t.Fatal(err)
	}
	return r
}

// Replicas only add or stop instances; env (or image, or any field that
// shapes an instance) replaces them, gradually.
func TestPatchWorkload(t *testing.T) {
	l := newLab(t, node("a", 8000), node("b", 8000))
	l.until(l.apply("1", 2).ID, nil)
	first := l.ids()

	r := l.patch(`{"replicas": 4}`, 1)
	if op := l.until(r.Operation.ID, l.bounds(2, 4)); op.Phase != operation.Succeeded || r.Box.Revision != 2 {
		t.Fatalf("scale up: %s rev %d", op.Phase, r.Box.Revision)
	}
	scaled := l.ids()
	if len(scaled) != 4 || !isSubset(first, scaled) {
		t.Fatalf("scale up replaced instances: %v -> %v", first, scaled)
	}
	r = l.patch(`{"replicas": 3}`, 0)
	l.until(r.Operation.ID, nil)
	down := l.ids()
	if len(down) != 3 || !isSubset(down, scaled) {
		t.Fatalf("scale down started new instances: %v -> %v", scaled, down)
	}

	r = l.patch(`{"env": [{"name": "MODE", "value": "fast"}]}`, 0)
	op := l.until(r.Operation.ID, l.bounds(3, 4)) // never below 3 ready, one surge
	after := l.ids()
	if op.Phase != operation.Succeeded || len(after) != 3 {
		t.Fatalf("env: %s %v", op.Phase, after)
	}
	for _, id := range after {
		if slices.Contains(down, id) {
			t.Errorf("instance %s kept its old env", id)
		}
	}
	rec, _, _ := l.m.getBox("shop")
	if env := rec.Bundle.Workloads[0].Spec.Env; len(env) != 1 || env[0].Value != "fast" || rec.Bundle.Workloads[0].Spec.Replicas != 3 {
		t.Errorf("recorded spec: %+v", rec.Bundle.Workloads[0].Spec)
	}

	// Same patch again: no new revision, nothing restarts.
	if r := l.patch(`{"env": [{"name": "MODE", "value": "fast"}]}`, 0); r.Changed {
		t.Error("unchanged patch recorded a revision")
	} else {
		l.until(r.Operation.ID, nil)
	}
	// null removes a field.
	l.until(l.patch(`{"env": null}`, 0).Operation.ID, nil)
	if rec, _, _ := l.m.getBox("shop"); rec.Bundle.Workloads[0].Spec.Env != nil {
		t.Error("env not removed")
	}
}

func TestPatchWorkloadRefusals(t *testing.T) {
	l := newLab(t, node("a", 8000))
	l.until(l.apply("1", 1).ID, nil)
	var inv *manifest.Error
	for body, check := range map[string]func(error) bool{
		`{"replicas": -1}`:                       func(err error) bool { return errors.As(err, &inv) },
		`{"imagee": "x"}`:                        func(err error) bool { return errors.Is(err, ErrInvalidPatch) },
		`["replicas"]`:                           func(err error) bool { return errors.Is(err, ErrInvalidPatch) },
		`{"env": [{"name": "1X", "value": ""}]}`: func(err error) bool { return errors.As(err, &inv) },
	} {
		if _, err := l.m.PatchWorkload("shop", "web", []byte(body), 0, "", "ops"); !check(err) {
			t.Errorf("%s: %v", body, err)
		}
	}
	if _, err := l.m.PatchWorkload("shop", "web", []byte(`{"replicas": 2}`), 7, "", "ops"); !errors.Is(err, ErrStaleRevision) {
		t.Errorf("stale revision: %v", err)
	}
	if _, err := l.m.PatchWorkload("shop", "api", []byte(`{}`), 0, "", "ops"); err == nil {
		t.Error("unknown workload accepted")
	}
}

func isSubset(sub, of []string) bool {
	for _, s := range sub {
		if !slices.Contains(of, s) {
			return false
		}
	}
	return true
}
