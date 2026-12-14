package volume

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/savana-id/kontiner/internal/store"
)

func seedVolume(t *testing.T, s Store, name, owner, content string) {
	t.Helper()
	if _, err := s.Create(context.Background(), name, owner); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Path(name), "file.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fnReplicator lets a test inject behaviour (e.g. a concurrent commit) into the
// replicate step.
type fnReplicator struct {
	fn func(ctx context.Context, snapPath, destStaging string) error
}

func (f fnReplicator) Replicate(ctx context.Context, snapPath, destStaging string) error {
	return f.fn(ctx, snapPath, destStaging)
}

func TestMoveSuccess(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := store.NewMemKV()
	seedVolume(t, src, "data", "node-a", "hello")

	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	o, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil)
	if err != nil {
		t.Fatalf("Move: %v", err)
	}
	if o.Owner != "node-b" || o.Generation != 2 {
		t.Errorf("ownership = %+v, want node-b gen 2", o)
	}

	// Destination now holds the volume with the moved data.
	if !dst.Exists("data") {
		t.Fatal("destination should have the volume")
	}
	dv, err := dst.Get("data")
	if err != nil {
		t.Fatal(err)
	}
	if dv.OwnerNode != "node-b" || dv.Generation != 2 {
		t.Errorf("dest meta = %+v, want owner node-b gen 2", dv)
	}
	b, err := os.ReadFile(filepath.Join(dst.Path("data"), "file.txt"))
	if err != nil || string(b) != "hello" {
		t.Errorf("dest data = %q, %v; want hello", b, err)
	}

	// Source volume is gone, and the destination can take the single writer.
	if src.Exists("data") {
		t.Error("source volume should be removed after commit")
	}
	if err := dst.Reserve("data", "inst-1"); err != nil {
		t.Errorf("destination should be able to reserve the writer: %v", err)
	}
}

func TestMoveRefusesWhenSourceWriterHeld(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	seedVolume(t, src, "data", "node-a", "hello")
	if err := src.Reserve("data", "inst-1"); err != nil {
		t.Fatal(err)
	}

	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, store.NewMemKV())
	if _, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil); !errors.Is(err, ErrWriterHeld) {
		t.Errorf("err = %v, want ErrWriterHeld", err)
	}
	if dst.Exists("data") {
		t.Error("nothing should have been created on the destination")
	}
}

func TestMoveAbortsOnVerifyMismatch(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := store.NewMemKV()
	seedVolume(t, src, "data", "node-a", "hello")

	// Replicate, then corrupt the staging copy so verification fails.
	repl := fnReplicator{fn: func(ctx context.Context, snap, staging string) error {
		if err := (CopyReplicator{}).Replicate(ctx, snap, staging); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(staging, "extra.txt"), []byte("x"), 0o644)
	}}

	m := NewMover(DirSnapshotter{}, repl, TreeVerifier{}, owners)
	if _, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil); !errors.Is(err, ErrVerifyMismatch) {
		t.Fatalf("err = %v, want ErrVerifyMismatch", err)
	}

	// Source is intact and still the sole owner; destination is cleaned up.
	if !src.Exists("data") {
		t.Error("source volume must survive an aborted move")
	}
	if dst.Exists("data") {
		t.Error("destination must be cleaned up after abort")
	}
	it, err := owners.Get(ownerKey("data"))
	if err != nil {
		t.Fatal(err)
	}
	var o Ownership
	_ = json.Unmarshal(it.Value, &o)
	if o.Owner != "node-a" {
		t.Errorf("owner after abort = %s, want node-a", o.Owner)
	}
	// Single-writer invariant intact: the source can still take its writer.
	if err := src.Reserve("data", "inst-1"); err != nil {
		t.Errorf("source should still be reservable after abort: %v", err)
	}
}

func TestMoveOwnershipConflict(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := store.NewMemKV()
	seedVolume(t, src, "data", "node-a", "hello")

	// Simulate a concurrent move committing while we replicate: copy the tree
	// (so verification passes), then bump the ownership record's revision.
	repl := fnReplicator{fn: func(ctx context.Context, snap, staging string) error {
		if err := (CopyReplicator{}).Replicate(ctx, snap, staging); err != nil {
			return err
		}
		it, err := owners.Get(ownerKey("data"))
		if err != nil {
			return err
		}
		var o Ownership
		_ = json.Unmarshal(it.Value, &o)
		b, _ := json.Marshal(Ownership{Owner: "node-c", Generation: o.Generation + 1})
		_, err = owners.Put(ownerKey("data"), b, it.Revision)
		return err
	}}

	m := NewMover(DirSnapshotter{}, repl, TreeVerifier{}, owners)
	if _, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil); !errors.Is(err, ErrOwnershipConflict) {
		t.Fatalf("err = %v, want ErrOwnershipConflict", err)
	}
	// Our partial destination was rolled back; source still present.
	if dst.Exists("data") {
		t.Error("destination must be rolled back on ownership conflict")
	}
	if !src.Exists("data") {
		t.Error("source must survive an ownership conflict")
	}
}

func TestMoveRefusesWhenNotOwner(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := store.NewMemKV()
	seedVolume(t, src, "data", "node-a", "hello")

	// Pre-set ownership to a different node.
	b, _ := json.Marshal(Ownership{Owner: "node-z", Generation: 1})
	if _, err := owners.Put(ownerKey("data"), b, 0); err != nil {
		t.Fatal(err)
	}

	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	if _, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil); !errors.Is(err, ErrNotOwner) {
		t.Errorf("err = %v, want ErrNotOwner", err)
	}
}

// faultyOwners wraps a KV and fails the first CAS Put (rev > 0) once, to
// simulate a lost/ambiguous commit response. applyOnFail controls whether the
// write actually took effect server-side before the response was lost.
type faultyOwners struct {
	store.KV
	failOnce    bool
	applyOnFail bool
}

func (f *faultyOwners) Put(key string, val []byte, rev int64) (int64, error) {
	if f.failOnce && rev > 0 {
		f.failOnce = false
		if f.applyOnFail {
			_, _ = f.KV.Put(key, val, rev)
		}
		return 0, errors.New("simulated network timeout")
	}
	return f.KV.Put(key, val, rev)
}

func TestMoveBlocksConcurrentStart(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	seedVolume(t, src, "data", "node-a", "hello")

	// While the move is replicating, an instance start on the source must be
	// blocked from acquiring the writer.
	var startErr error
	repl := fnReplicator{fn: func(ctx context.Context, snap, staging string) error {
		startErr = src.Reserve("data", "inst-1")
		return (CopyReplicator{}).Replicate(ctx, snap, staging)
	}}
	m := NewMover(DirSnapshotter{}, repl, TreeVerifier{}, store.NewMemKV())
	if _, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if !errors.Is(startErr, ErrWriterHeld) {
		t.Errorf("concurrent start error = %v, want ErrWriterHeld", startErr)
	}
}

func TestMoveAmbiguousCommitButApplied(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := &faultyOwners{KV: store.NewMemKV(), failOnce: true, applyOnFail: true}
	seedVolume(t, src, "data", "node-a", "hello")

	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	o, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil)
	if err != nil {
		t.Fatalf("commit applied despite lost response should succeed: %v", err)
	}
	if o.Owner != "node-b" {
		t.Errorf("ownership = %+v, want node-b", o)
	}
	if src.Exists("data") || !dst.Exists("data") {
		t.Error("an applied-but-ambiguous commit should still finish the move")
	}
}

func TestMoveAmbiguousCommitNotApplied(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := &faultyOwners{KV: store.NewMemKV(), failOnce: true, applyOnFail: false}
	seedVolume(t, src, "data", "node-a", "hello")

	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	_, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil)
	if err == nil {
		t.Fatal("expected a deferred-cleanup error on unknown commit outcome")
	}
	// On an unknown outcome we must NOT delete the destination, and the source
	// must remain (reconciler decides later).
	if !dst.Exists("data") {
		t.Error("destination must not be deleted on an unknown commit outcome")
	}
	if !src.Exists("data") {
		t.Error("source must survive an unknown commit outcome")
	}
}
