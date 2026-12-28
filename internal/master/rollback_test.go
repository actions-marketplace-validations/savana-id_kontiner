package master

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// shopAt3 is a lab whose Box shop has the revisions 1, 2, and 3.
func shopAt3(t *testing.T) *lab {
	l := newLab(t, node("a", 8000))
	for _, image := range []string{"1", "2", "3"} {
		l.until(l.apply(image, 1).ID, nil)
	}
	return l
}

func (l *lab) image() (int64, string) {
	l.t.Helper()
	rec, err := l.m.GetBox("shop")
	if err != nil {
		l.t.Fatal(err)
	}
	_, tag, _ := strings.Cut(rec.Bundle.Workloads[0].Spec.Image, "web:")
	return rec.Revision, tag
}

func (l *lab) wantImage(revision int64, tag string) {
	l.t.Helper()
	if r, got := l.image(); r != revision || got != tag {
		l.t.Errorf("the Box is at revision %d with image %s, want %d with %s", r, got, revision, tag)
	}
}

func TestRollbackIfRevision(t *testing.T) {
	l := shopAt3(t)
	before, err := l.m.KV.List("")
	if err != nil {
		t.Fatal(err)
	}
	for _, stale := range []int64{1, 2, 4} {
		if _, err := l.m.RollbackBox("shop", 1, stale, "", "ops"); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("if revision %d: %v", stale, err)
		}
	}
	after, _ := l.m.KV.List("")
	if len(after) != len(before) {
		t.Errorf("a refused rollback stored something: %d keys, were %d", len(after), len(before))
	}
	for k, it := range before {
		if after[k].Revision != it.Revision {
			t.Errorf("a refused rollback changed %s", k)
		}
	}

	r, err := l.m.RollbackBox("shop", 1, 3, "key", "ops")
	if err != nil {
		t.Fatal(err)
	}
	l.wantImage(4, "1")
	// A retry whose first answer was lost gets the same operation, although
	// the Box is no longer at revision 3. Someone else's key is no retry.
	if again, err := l.m.RollbackBox("shop", 1, 3, "key", "ops"); err != nil || again.Operation.ID != r.Operation.ID {
		t.Errorf("retry: %s %v, want %s", again.Operation.ID, err, r.Operation.ID)
	}
	if _, err := l.m.RollbackBox("shop", 1, 3, "key", "other"); !errors.Is(err, ErrStaleRevision) {
		t.Errorf("another caller with the same key: %v", err)
	}
	l.until(r.Operation.ID, nil)
	l.wantImage(4, "1")
}

// hookKV runs hook once, just before the first new operation is stored.
type hookKV struct {
	store.KV
	hook func()
}

func (h *hookKV) Put(key string, value []byte, expected int64) (int64, error) {
	if f := h.hook; f != nil && strings.HasPrefix(key, "operations/") {
		h.hook = nil
		f()
	}
	return h.KV.Put(key, value, expected)
}

// Someone changes the Box after the rollback looked at it and before its
// operation holds the Box.
func TestRollbackIfRevisionLateChange(t *testing.T) {
	for _, conditional := range []bool{true, false} {
		l := shopAt3(t)
		kv := &hookKV{KV: l.m.KV}
		l.m.Operations = operation.NewStore(kv)
		kv.hook = func() { l.until(l.apply("4", 1).ID, nil) }
		if !conditional { // as before: the last one wins
			if _, err := l.m.RollbackBox("shop", 1, 0, "", "ops"); err != nil {
				t.Fatal(err)
			}
			l.wantImage(5, "1")
			continue
		}
		if _, err := l.m.RollbackBox("shop", 1, 3, "", "ops"); !errors.Is(err, ErrStaleRevision) {
			t.Fatalf("late change: %v", err)
		}
		l.wantImage(4, "4")
		// The refused operation does not hold the Box.
		l.until(l.apply("5", 1).ID, nil)
		l.wantImage(5, "5")

		// A patch has the same condition.
		kv.hook = func() { l.until(l.apply("6", 1).ID, nil) }
		if _, err := l.m.PatchWorkload("shop", "web", []byte(`{"replicas":2}`), 5, "", "ops"); !errors.Is(err, ErrStaleRevision) {
			t.Fatalf("late change before a patch: %v", err)
		}
		l.wantImage(6, "6")
	}
}

// Of many changes at once from the same revision, one is made.
func TestRollbackIfRevisionConcurrent(t *testing.T) {
	l := shopAt3(t)
	var wg sync.WaitGroup
	errs := make([]error, 24)
	for i := range errs {
		wg.Go(func() {
			if i%3 == 0 {
				_, errs[i] = l.m.PatchWorkload("shop", "web", []byte(`{"replicas":2}`), 3, "", "ops")
			} else {
				_, errs[i] = l.m.RollbackBox("shop", int64(i%3), 3, "", "ops")
			}
		})
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		switch {
		case err == nil:
			made++
		case !errors.Is(err, ErrStaleRevision) && !errors.Is(err, operation.ErrTargetBusy):
			t.Error(err)
		}
	}
	if r, _ := l.image(); made != 1 || r != 4 {
		t.Errorf("%d changes made, the Box is at revision %d", made, r)
	}
}
