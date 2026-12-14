package operation

import (
	"errors"
	"sync"
	"testing"

	"github.com/savana-id/kontiner/internal/store"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(store.NewMemKV())
}

func TestCreateAndGet(t *testing.T) {
	s := newStore(t)
	op, err := s.Create("apply", "workload/notes", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if op.Phase != Pending || op.ID == "" {
		t.Errorf("unexpected op %+v", op)
	}
	got, err := s.Get(op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != op.ID {
		t.Errorf("Get ID = %s, want %s", got.ID, op.ID)
	}
}

func TestCreateIdempotent(t *testing.T) {
	s := newStore(t)
	a, err := s.Create("apply", "workload/notes", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create("apply", "workload/notes", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Errorf("same idempotency key gave different ops: %s != %s", a.ID, b.ID)
	}
}

func TestIdempotentAfterCompletion(t *testing.T) {
	s := newStore(t)
	a, _ := s.Create("apply", "workload/notes", "key-1")
	if _, err := s.Advance(a.ID, Succeeded, ""); err != nil {
		t.Fatal(err)
	}
	// Retry with the same key after completion returns the original op.
	b, err := s.Create("apply", "workload/notes", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != a.ID {
		t.Errorf("post-completion retry gave new op %s, want %s", b.ID, a.ID)
	}
	if b.Phase != Succeeded {
		t.Errorf("returned op phase = %s, want Succeeded", b.Phase)
	}
}

func TestIdempotencyMismatch(t *testing.T) {
	s := newStore(t)
	if _, err := s.Create("apply", "workload/notes", "key-1"); err != nil {
		t.Fatal(err)
	}
	// Same key, different type.
	if _, err := s.Create("restart", "workload/notes", "key-1"); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Errorf("type change: err = %v, want ErrIdempotencyMismatch", err)
	}
	// Same key, different target.
	if _, err := s.Create("apply", "workload/other", "key-1"); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Errorf("target change: err = %v, want ErrIdempotencyMismatch", err)
	}
}

func TestTargetBusy(t *testing.T) {
	s := newStore(t)
	if _, err := s.Create("apply", "workload/notes", "key-1"); err != nil {
		t.Fatal(err)
	}
	// Different key, same target, first op still running.
	if _, err := s.Create("restart", "workload/notes", "key-2"); !errors.Is(err, ErrTargetBusy) {
		t.Errorf("err = %v, want ErrTargetBusy", err)
	}
}

func TestTargetFreedAfterTerminal(t *testing.T) {
	s := newStore(t)
	a, _ := s.Create("apply", "workload/notes", "key-1")
	if _, err := s.Advance(a.ID, Failed, "boom"); err != nil {
		t.Fatal(err)
	}
	// Target is free again for a new operation.
	b, err := s.Create("restart", "workload/notes", "key-2")
	if err != nil {
		t.Fatalf("target should be free after terminal: %v", err)
	}
	if b.ID == a.ID {
		t.Error("expected a distinct new operation")
	}
}

func TestProgressAndAdvance(t *testing.T) {
	s := newStore(t)
	op, _ := s.Create("move", "volume/notes-data", "key-1")

	if _, err := s.RecordProgress(op.ID, "prepare"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Advance(op.ID, Running, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != Running {
		t.Errorf("phase = %s, want Running", got.Phase)
	}
	// progress has: prepare, then "phase -> Running"
	if len(got.Progress) < 2 {
		t.Fatalf("expected progress entries, got %+v", got.Progress)
	}
	for _, p := range got.Progress {
		if p.Time.IsZero() {
			t.Error("progress entry missing timestamp")
		}
	}
	final, err := s.Advance(op.ID, Succeeded, "done")
	if err != nil {
		t.Fatal(err)
	}
	if !final.Phase.Terminal() || final.Reason != "done" {
		t.Errorf("unexpected final op %+v", final)
	}
}

// TestConcurrentCreateSameKey ensures racing Creates with one key yield one op.
func TestConcurrentCreateSameKey(t *testing.T) {
	s := newStore(t)
	const n = 16
	ids := make([]string, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			op, err := s.Create("apply", "workload/notes", "key-1")
			if err != nil {
				t.Errorf("Create: %v", err)
				return
			}
			ids[i] = op.ID
		}(i)
	}
	wg.Wait()

	first := ids[0]
	for i, id := range ids {
		if id != first {
			t.Fatalf("goroutine %d got op %s, want %s (all should match)", i, id, first)
		}
	}
}
