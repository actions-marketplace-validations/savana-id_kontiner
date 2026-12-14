package operation

import (
	"errors"
	"sync"
	"testing"

	"github.com/savana-id/kontiner/internal/store"
)

func TestTransitionGuardsPhase(t *testing.T) {
	s := NewStore(store.NewMemKV())
	op, _ := s.Create("apply-box", "box/web", "")
	if _, err := s.Transition(op.ID, []Phase{Running}, Succeeded, ""); !errors.Is(err, ErrPhaseChanged) {
		t.Errorf("wrong from-phase: %v", err)
	}
	if _, err := s.Advance(op.ID, Aborted, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Advance(op.ID, Running, ""); !errors.Is(err, ErrPhaseChanged) {
		t.Errorf("a finished operation moved: %v", err)
	}
}

func TestTransitionRaceHasOneWinner(t *testing.T) {
	for i := 0; i < 200; i++ {
		s := NewStore(store.NewMemKV())
		op, _ := s.Create("apply-box", "box/web", "")
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j, to := range []Phase{Running, Aborted} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[j] = s.Transition(op.ID, []Phase{Pending}, to, "")
			}()
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("run %d: both or neither won: %v", i, errs)
		}
		got, _ := s.Get(op.ID)
		_, err := s.Create("apply-box", "box/web", "")
		if got.Phase == Aborted && err != nil {
			t.Fatalf("aborted op still holds the lock: %v", err)
		}
		if got.Phase == Running && !errors.Is(err, ErrTargetBusy) {
			t.Fatalf("running op lost its lock: %v", err)
		}
	}
}
