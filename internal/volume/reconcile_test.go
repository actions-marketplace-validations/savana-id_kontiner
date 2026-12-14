package volume

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/store"
)

func inactive(string) bool { return false }

func actions(cs []Cleanup) string {
	var s []string
	for _, c := range cs {
		s = append(s, c.Volume+": "+c.Action)
	}
	return strings.Join(s, "\n")
}

func readFile(t *testing.T, s Store, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.Path(name), "file.txt"))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(b)
}

// The commit response was lost and the CAS never applied: the source stays
// the volume and becomes writable again; the destination copy is removed.
func TestReconcileCommitNotApplied(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := &faultyOwners{KV: store.NewMemKV(), failOnce: true}
	seedVolume(t, src, "data", "node-a", "hello")
	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	if _, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil); err == nil {
		t.Fatal("expected an unknown commit outcome")
	}

	got, err := dst.ReconcileMoves(ctx, "node-b", KVOwners(owners), DirSnapshotter{}, inactive)
	if err != nil {
		t.Fatal(err)
	}
	if dst.Exists("data") || !strings.Contains(actions(got), "deleted stale copy") {
		t.Errorf("destination after reconcile: exists=%v\n%s", dst.Exists("data"), actions(got))
	}
	if _, err := os.Stat(filepath.Join(dst.root, "data")); !os.IsNotExist(err) {
		t.Error("destination volume directory left")
	}
	got, err = src.ReconcileMoves(ctx, "node-a", KVOwners(owners), DirSnapshotter{}, inactive)
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, src, "data") != "hello" {
		t.Error("source data changed")
	}
	if _, err := os.Stat(src.moveSnapPath("data", "op-1")); !os.IsNotExist(err) {
		t.Error("transfer snapshot left on the source")
	}
	if err := src.Reserve("data", "web-1"); err != nil {
		t.Errorf("source not writable again: %v\n%s", err, actions(got))
	}
}

// The CAS applied but the mover died before removing the source: the
// destination is the volume; the stale source copy is deleted.
func TestReconcileCommitAppliedSourceLeft(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := &faultyOwners{KV: store.NewMemKV(), failOnce: true}
	seedVolume(t, src, "data", "node-a", "hello")
	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil)
	// The commit lands after all (e.g. etcd applied it before the timeout).
	cur, _, _ := m.loadOwnerNoBootstrap("data")
	it, _ := owners.Get(ownerKey("data"))
	b, _ := json.Marshal(Ownership{Owner: "node-b", Generation: cur.Generation + 1})
	if _, err := owners.Put(ownerKey("data"), b, it.Revision); err != nil {
		t.Fatal(err)
	}

	got, err := src.ReconcileMoves(ctx, "node-a", KVOwners(owners), DirSnapshotter{}, inactive)
	if err != nil {
		t.Fatal(err)
	}
	if src.Exists("data") {
		t.Errorf("stale source kept:\n%s", actions(got))
	}
	got, err = dst.ReconcileMoves(ctx, "node-b", KVOwners(owners), DirSnapshotter{}, inactive)
	if err != nil {
		t.Fatal(err)
	}
	if !dst.Exists("data") || readFile(t, dst, "data") != "hello" {
		t.Errorf("destination lost:\n%s", actions(got))
	}
	for _, c := range got {
		if !c.Done {
			t.Errorf("unexpected finding on the owner: %+v", c)
		}
	}
}

// A crash during replication leaves a staging copy, a snapshot, and the
// source hold: all removed once the move is no longer running, never while
// it runs.
func TestReconcileInterruptedTransfer(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := store.NewMemKV()
	seedVolume(t, src, "data", "node-a", "hello")
	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	// Freeze the state mid-transfer: the "crash" happens inside Replicate.
	m.Repl = fnReplicator{fn: func(ctx context.Context, snap, staging string) error {
		if err := (CopyReplicator{}).Replicate(ctx, snap, staging); err != nil {
			return err
		}
		panic("crash")
	}}
	func() {
		defer func() { recover() }()
		m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-7", nil)
	}()
	if _, err := os.Stat(dst.stagingPath("data", "op-7")); err != nil {
		t.Fatalf("no staging left to reconcile: %v", err)
	}

	running := func(op string) bool { return op == "op-7" }
	got, _ := dst.ReconcileMoves(ctx, "node-b", KVOwners(owners), DirSnapshotter{}, running)
	got2, _ := src.ReconcileMoves(ctx, "node-a", KVOwners(owners), DirSnapshotter{}, running)
	if _, err := os.Stat(dst.stagingPath("data", "op-7")); err != nil {
		t.Errorf("staging of a running move removed:\n%s", actions(got))
	}
	if w, _ := src.Writer("data"); w != "move/op-7" {
		t.Errorf("hold of a running move released (%q):\n%s", w, actions(got2))
	}

	dst.ReconcileMoves(ctx, "node-b", KVOwners(owners), DirSnapshotter{}, inactive)
	src.ReconcileMoves(ctx, "node-a", KVOwners(owners), DirSnapshotter{}, inactive)
	if _, err := os.Stat(filepath.Join(dst.root, "data")); !os.IsNotExist(err) {
		t.Error("destination leftovers not removed")
	}
	if w, _ := src.Writer("data"); w != "" {
		t.Errorf("source hold left: %q", w)
	}
	if _, err := os.Stat(src.moveSnapPath("data", "op-7")); !os.IsNotExist(err) {
		t.Error("snapshot left")
	}
	if readFile(t, src, "data") != "hello" {
		t.Error("source data changed")
	}
}

type brokenKV struct{ store.KV }

func (brokenKV) Get(string) (store.Item, error) { return store.Item{}, errors.New("etcd unavailable") }

// Nothing is deleted on an uncertain ownership answer or while an instance
// still writes to a stale copy.
func TestReconcileRefusesWhenUncertainOrInUse(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	seedVolume(t, src, "data", "node-a", "hello")
	got, err := src.ReconcileMoves(ctx, "node-a", KVOwners(brokenKV{store.NewMemKV()}), DirSnapshotter{}, inactive)
	if err == nil || !src.Exists("data") || !strings.Contains(actions(got), "ownership unreadable") {
		t.Errorf("uncertain owner: err=%v exists=%v\n%s", err, src.Exists("data"), actions(got))
	}

	owners := store.NewMemKV()
	b, _ := json.Marshal(Ownership{Owner: "node-b", Generation: 9})
	owners.Put(ownerKey("data"), b, 0)
	if err := src.Reserve("data", "web-1"); err != nil {
		t.Fatal(err)
	}
	got, err = src.ReconcileMoves(ctx, "node-a", KVOwners(owners), DirSnapshotter{}, inactive)
	if err != nil || !src.Exists("data") || !strings.Contains(actions(got), "in use by web-1") || got[0].Done {
		t.Errorf("in-use stale copy: err=%v exists=%v\n%s", err, src.Exists("data"), actions(got))
	}
	// A volume never moved (no ownership record) is left alone.
	other := NewStore(t.TempDir(), DirSubvolumer{})
	seedVolume(t, other, "logs", "node-a", "x")
	if got, _ := other.ReconcileMoves(ctx, "node-a", KVOwners(store.NewMemKV()), DirSnapshotter{}, inactive); len(got) != 0 || !other.Exists("logs") {
		t.Errorf("never-moved volume touched:\n%s", actions(got))
	}
}

// A move from a to b after the backup, then a restore: the record says a
// owns the volume again at the old generation. b's copy is the newest
// data and must survive; the restored record must not be obeyed blindly.
func TestReconcileKeepsCopyNewerThanRestoredRecord(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := store.NewMemKV()
	seedVolume(t, src, "data", "node-a", "hello")
	m := NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, owners)
	// The record as it was at backup time (bootstrapped by the move).
	if _, _, err := m.loadOwner("data", src); err != nil {
		t.Fatal(err)
	}
	backup, _, _ := LoadOwnership(owners, "data")
	if _, err := m.Move(ctx, "data", src, dst, "node-a", "node-b", "op-1", nil); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dst.Path("data"), "file.txt"), []byte("newer"), 0o644)
	// Restore: the record goes back.
	it, _ := owners.Get(ownerKey("data"))
	b, _ := json.Marshal(backup)
	if _, err := owners.Put(ownerKey("data"), b, it.Revision); err != nil {
		t.Fatal(err)
	}
	got, err := dst.ReconcileMoves(ctx, "node-b", KVOwners(owners), DirSnapshotter{}, inactive)
	if err != nil {
		t.Fatal(err)
	}
	if !dst.Exists("data") || readFile(t, dst, "data") != "newer" {
		t.Fatalf("newest copy deleted after restore:\n%s", actions(got))
	}
	if len(got) != 1 || got[0].Done || !strings.Contains(got[0].Action, "conflict") {
		t.Errorf("conflict not reported:\n%s", actions(got))
	}
}

// The commit applied but the destination's confirmation was not written:
// the record confirms it, and the copy is kept and confirmed.
func TestReconcileConfirmsPendingCommittedCopy(t *testing.T) {
	ctx := context.Background()
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	owners := store.NewMemKV()
	seedVolume(t, dst, "data", "node-b", "hello")
	v, _ := dst.Get("data")
	v.Generation, v.PendingMove = 5, "op-3"
	dst.writeMeta(v)
	b, _ := json.Marshal(Ownership{Owner: "node-b", Generation: 5})
	owners.Put(ownerKey("data"), b, 0)
	got, err := dst.ReconcileMoves(ctx, "node-b", KVOwners(owners), DirSnapshotter{}, inactive)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := dst.Get("data"); v.PendingMove != "" || !dst.Exists("data") {
		t.Errorf("pending copy not confirmed: %+v\n%s", v, actions(got))
	}
}
