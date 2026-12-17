package master

import (
	"testing"

	"github.com/savana-id/kontiner/internal/operation"
)

func ids(l *lab) map[string]bool {
	all, _, _ := l.m.assignments()
	out := map[string]bool{}
	for id, a := range all {
		if !a.Stop {
			out[id] = true
		}
	}
	return out
}

// kt rollout restart replaces every instance with a rolling update that
// never drops below replicas, and applying the same manifest afterwards
// restarts nothing again.
func TestRestartWorkloadRolls(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.apply("1", 2).ID, nil)
	before := ids(l)
	res, err := l.m.RestartWorkload("shop", "web", l.now, "", "ops/ci")
	if err != nil || !res.Changed {
		t.Fatalf("restart: %v changed=%v", err, res.Changed)
	}
	op := l.until(res.Operation.ID, l.bounds(2, 3))
	byRev, r, _ := l.count()
	if op.Phase != operation.Succeeded || byRev[2] != 2 || r != 2 {
		t.Fatalf("after restart: %s %q %v ready=%d", op.Phase, op.Reason, byRev, r)
	}
	for id := range ids(l) {
		if before[id] {
			t.Errorf("instance %s was not replaced", id)
		}
	}
	after := ids(l)
	op = l.until(l.apply("1", 2).ID, nil)
	if rec, _ := l.m.GetBox("shop"); op.Phase != operation.Succeeded || rec.Revision != 2 || rec.Bundle.Workloads[0].Spec.RestartedAt == "" {
		t.Fatalf("re-apply: %s revision %d restartedAt %q", op.Phase, rec.Revision, rec.Bundle.Workloads[0].Spec.RestartedAt)
	}
	for id := range ids(l) {
		if !after[id] {
			t.Errorf("re-applying the manifest restarted again: new instance %s", id)
		}
	}
}

// kt delete instance places a ready replacement before it stops the
// instance, and records no revision.
func TestReplaceInstanceSurgesFirst(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.apply("1", 1).ID, nil)
	var victim string
	for id := range ids(l) {
		victim = id
	}
	res, err := l.m.ReplaceInstance(victim, "", "ops/ci")
	if err != nil || res.Operation.ID == "" || res.Changed {
		t.Fatalf("replace: %v op=%q changed=%v", err, res.Operation.ID, res.Changed)
	}
	op := l.until(res.Operation.ID, l.bounds(1, 2))
	byRev, r, _ := l.count()
	if op.Phase != operation.Succeeded || byRev[1] != 1 || r != 1 {
		t.Fatalf("after replace: %s %q %v ready=%d", op.Phase, op.Reason, byRev, r)
	}
	if ids(l)[victim] {
		t.Errorf("instance %s still running", victim)
	}
	if _, err := l.m.ReplaceInstance("nope", "", "ops/ci"); err == nil {
		t.Error("replacing an unknown instance succeeded")
	}
}
