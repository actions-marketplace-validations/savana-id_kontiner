package master

import (
	"errors"
	"testing"
)

// A Box that changes after ApplyBoxAt has looked is still not overwritten:
// recordApply looks again, when nothing else can change the Box.
func TestApplyBoxAtLooksAgain(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.apply("1", 1).ID, nil)
	rec, err := l.m.GetBox("shop")
	if err != nil {
		t.Fatal(err)
	}
	b := rec.Bundle
	b.Workloads[0].Spec.Image = "registry.lab.example/web:9"
	for _, from := range []origin{{ifNew: true}, {ifRevision: 7}} {
		if _, err := l.m.applyBox(&b, "", "ops/ci", true, from); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("%+v: %v", from, err)
		}
	}
	if now, err := l.m.GetBox("shop"); err != nil || now.Revision != rec.Revision || now.Digest != rec.Digest {
		t.Errorf("the Box changed: %+v %v", now, err)
	}
}
