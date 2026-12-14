package operation

import (
	"errors"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/store"
)

func holder(t *testing.T, kv store.KV, target string) string {
	t.Helper()
	it, err := kv.Get(activeKey(target))
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(it.Value)
}

func TestMoveReservesEveryTarget(t *testing.T) {
	kv := store.NewMemKV()
	s := NewStore(kv)
	mv, err := s.CreateRequest(Request{Type: "move", Target: "workload/shop/db",
		Also: []string{"volume/pg-wal", "volume/pg-data", "volume/pg-data"}, IdempotencyKey: "k1", Caller: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if len(mv.Also) != 2 || mv.Also[0] != "volume/pg-data" {
		t.Errorf("also = %v, want sorted and unique", mv.Also)
	}
	for _, tg := range []string{"workload/shop/db", "volume/pg-data", "volume/pg-wal"} {
		if h := holder(t, kv, tg); h != mv.ID {
			t.Errorf("%s held by %q", tg, h)
		}
	}
	// Any one of its targets makes another operation busy.
	if _, err := s.Create("volume-backup", "volume/pg-wal", ""); !errors.Is(err, ErrTargetBusy) {
		t.Errorf("backup of a moving volume: %v", err)
	}
	// The same request retried returns the move; a different volume set is
	// a different request.
	if again, err := s.CreateRequest(Request{Type: "move", Target: "workload/shop/db",
		Also: []string{"volume/pg-data", "volume/pg-wal"}, IdempotencyKey: "k1", Caller: "ops"}); err != nil || again.ID != mv.ID {
		t.Errorf("retry: %v %v", again.ID, err)
	}
	if _, err := s.CreateRequest(Request{Type: "move", Target: "workload/shop/db",
		Also: []string{"volume/pg-data"}, IdempotencyKey: "k1", Caller: "ops"}); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Errorf("changed volume set: %v", err)
	}
	if _, err := s.Transition(mv.ID, nil, Aborted, "aborted before commit"); err != nil {
		t.Fatal(err)
	}
	for _, tg := range []string{"workload/shop/db", "volume/pg-data", "volume/pg-wal"} {
		if h := holder(t, kv, tg); h != "" {
			t.Errorf("%s still held by %q after the move ended", tg, h)
		}
	}
}

// A move that finds one of its volumes busy takes nothing.
func TestMoveBusyVolumeRollsBack(t *testing.T) {
	kv := store.NewMemKV()
	s := NewStore(kv)
	bk, err := s.Create("volume-backup", "volume/pg-wal", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateRequest(Request{Type: "move", Target: "workload/shop/db", Also: []string{"volume/pg-data", "volume/pg-wal"}})
	if !errors.Is(err, ErrTargetBusy) {
		t.Fatalf("move over a busy volume: %v", err)
	}
	if h := holder(t, kv, "workload/shop/db"); h != "" {
		t.Errorf("workload left locked by %q", h)
	}
	if h := holder(t, kv, "volume/pg-data"); h != "" {
		t.Errorf("first volume left locked by %q", h)
	}
	if h := holder(t, kv, "volume/pg-wal"); h != bk.ID {
		t.Errorf("busy volume's lock taken over: %q", h)
	}
	if ops, _ := s.List(); len(ops) != 1 {
		t.Errorf("orphan operations left: %d", len(ops))
	}
}

// The creator died after taking some locks: the operation never started,
// and recovery fails it and frees what it took. A complete one is kept.
func TestRecoverIncompleteReservation(t *testing.T) {
	kv := store.NewMemKV()
	s := NewStore(kv)
	start := time.Now()
	s.now = func() time.Time { return start }
	ok, err := s.CreateRequest(Request{Type: "move", Target: "workload/a/x", Also: []string{"volume/x"}})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the crash: an op holding its primary lock but not volume/y.
	stuck := Operation{ID: "stuck", Type: "move", Target: "workload/b/y", Also: []string{"volume/y"}, Phase: Pending, CreatedAt: start}
	if _, err := s.put(stuck, 0); err != nil {
		t.Fatal(err)
	}
	kv.Put(activeKey("workload/b/y"), []byte("stuck"), 0)

	if got, _ := s.RecoverIncomplete(time.Minute); len(got) != 0 {
		t.Errorf("recovered within the grace: %v", got)
	}
	s.now = func() time.Time { return start.Add(2 * time.Minute) }
	got, err := s.RecoverIncomplete(time.Minute)
	if err != nil || len(got) != 1 || got[0].ID != "stuck" || got[0].Phase != Failed {
		t.Fatalf("recover: %+v %v", got, err)
	}
	if h := holder(t, kv, "workload/b/y"); h != "" {
		t.Errorf("partial lock kept: %q", h)
	}
	if op, _ := s.Get(ok.ID); op.Phase != Pending || holder(t, kv, "volume/x") != ok.ID {
		t.Errorf("complete reservation disturbed: %s", op.Phase)
	}
}
