package volume

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func mustCreate(t *testing.T, s Store, name string) {
	t.Helper()
	if _, err := s.Create(context.Background(), name, "worker-a"); err != nil {
		t.Fatalf("Create(%q): %v", name, err)
	}
}

func TestReserveAndRelease(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, "notes-data")

	if holder, err := s.Writer("notes-data"); err != nil || holder != "" {
		t.Fatalf("Writer before reserve = %q, %v; want empty", holder, err)
	}
	if err := s.Reserve("notes-data", "inst-1"); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if holder, err := s.Writer("notes-data"); err != nil || holder != "inst-1" {
		t.Fatalf("Writer after reserve = %q, %v; want inst-1", holder, err)
	}

	// A second instance cannot take the writable attachment.
	err := s.Reserve("notes-data", "inst-2")
	if !errors.Is(err, ErrWriterHeld) {
		t.Fatalf("Reserve by second instance err = %v; want ErrWriterHeld", err)
	}

	// Release by a non-holder is refused.
	if err := s.Release("notes-data", "inst-2"); !errors.Is(err, ErrWriterHeld) {
		t.Fatalf("Release by non-holder err = %v; want ErrWriterHeld", err)
	}

	// The holder releases, then another instance can reserve.
	if err := s.Release("notes-data", "inst-1"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := s.Reserve("notes-data", "inst-2"); err != nil {
		t.Fatalf("Reserve after release: %v", err)
	}
}

// TestReserveIdempotentRetry covers an agent retrying after a crash: the lock
// file is left behind, and the same instance reclaims it without error.
func TestReserveIdempotentRetry(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, "notes-data")

	if err := s.Reserve("notes-data", "inst-1"); err != nil {
		t.Fatalf("first Reserve: %v", err)
	}
	// Simulate a crash: lock persists; the same instance re-reserves.
	if err := s.Reserve("notes-data", "inst-1"); err != nil {
		t.Fatalf("idempotent re-Reserve: %v", err)
	}
	if holder, _ := s.Writer("notes-data"); holder != "inst-1" {
		t.Fatalf("holder = %q; want inst-1", holder)
	}
}

// TestReserveConcurrent starts many instances racing for the same volume and
// checks exactly one wins the writable attachment.
func TestReserveConcurrent(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, "notes-data")

	const n = 32
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	heldErrs := 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := s.Reserve("notes-data", instanceName(i))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				winners++
			case errors.Is(err, ErrWriterHeld):
				heldErrs++
			default:
				t.Errorf("unexpected Reserve error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if winners != 1 {
		t.Fatalf("got %d winners, want exactly 1", winners)
	}
	if heldErrs != n-1 {
		t.Fatalf("got %d ErrWriterHeld, want %d", heldErrs, n-1)
	}
}

// TestDeleteInUseFails shows a reserved volume cannot be deleted.
func TestDeleteInUseFails(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	mustCreate(t, s, "notes-data")

	if err := s.Reserve("notes-data", "inst-1"); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := s.Delete(ctx, "notes-data"); err == nil {
		t.Fatal("Delete of reserved volume should fail")
	}
	if err := s.Release("notes-data", "inst-1"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := s.Delete(ctx, "notes-data"); err != nil {
		t.Fatalf("Delete after release: %v", err)
	}
}

func instanceName(i int) string {
	return "inst-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
}
