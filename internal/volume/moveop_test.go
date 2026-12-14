package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

type moveLab struct {
	src, dst Store
	ops      *operation.Store
	owners   store.KV
	m        *Mover
	op       operation.Operation
}

func newMoveLab(t *testing.T) *moveLab {
	t.Helper()
	kv := store.NewMemKV()
	l := &moveLab{src: NewStore(t.TempDir(), DirSubvolumer{}), dst: NewStore(t.TempDir(), DirSubvolumer{}),
		ops: operation.NewStore(kv), owners: kv}
	seedVolume(t, l.src, "data", "node-a", "hello")
	l.m = NewMover(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{}, kv)
	tgt, also := MoveTargets("shop/db", []string{"data"})
	op, err := l.ops.CreateRequest(operation.Request{Type: "volume-move", Target: tgt, Also: also})
	if err != nil {
		t.Fatal(err)
	}
	l.op = op
	return l
}

func (l *moveLab) run() (operation.Operation, error) {
	return l.m.RunMove(context.Background(), l.ops, l.op.ID, "data", l.src, l.dst, "node-a", "node-b")
}

// checkRolledBack: the source is still the volume and writable, nothing of
// the move is left, and the volume can be operated on again.
func (l *moveLab) checkRolledBack(t *testing.T) {
	t.Helper()
	if !l.src.Exists("data") || readFile(t, l.src, "data") != "hello" {
		t.Error("source changed")
	}
	if _, err := os.Stat(filepath.Join(l.dst.root, "data")); !os.IsNotExist(err) {
		t.Error("destination leftovers")
	}
	if _, err := os.Stat(l.src.moveSnapPath("data", l.op.ID)); !os.IsNotExist(err) {
		t.Error("snapshot left")
	}
	if w, _ := l.src.Writer("data"); w != "" {
		t.Errorf("source still held by %q", w)
	}
	if o, ok, _ := LoadOwnership(l.owners, "data"); ok && o.Owner != "node-a" {
		t.Errorf("ownership moved: %+v", o)
	}
	if _, err := l.ops.Create("volume-backup", "volume/data", ""); err != nil {
		t.Errorf("volume still reserved: %v", err)
	}
}

func TestRunMoveSucceeds(t *testing.T) {
	l := newMoveLab(t)
	op, err := l.run()
	if err != nil || op.Phase != operation.Succeeded {
		t.Fatalf("%s %v", op.Phase, err)
	}
	if readFile(t, l.dst, "data") != "hello" || l.src.Exists("data") {
		t.Error("volume not moved")
	}
	if len(op.Progress) < 5 {
		t.Errorf("progress not recorded: %+v", op.Progress)
	}
}

// An abort at each step before the commit rolls back to the source.
func TestRunMoveAbortBeforeCommit(t *testing.T) {
	for _, at := range []string{"start", "snapshot", "replicate", "verify"} {
		t.Run(at, func(t *testing.T) {
			l := newMoveLab(t)
			abort := func() {
				if _, err := RequestAbort(l.ops, l.op.ID); err != nil {
					t.Fatal(err)
				}
			}
			switch at {
			case "start":
				abort()
			case "snapshot":
				l.m.Snap = hookSnap{DirSnapshotter{}, abort}
			case "replicate":
				l.m.Repl = fnReplicator{fn: func(ctx context.Context, snap, staging string) error {
					abort()
					return (CopyReplicator{}).Replicate(ctx, snap, staging)
				}}
			case "verify":
				l.m.Ver = hookVer{TreeVerifier{}, abort}
			}
			op, err := l.run()
			if err != nil || op.Phase != operation.Aborted {
				t.Fatalf("phase %s %v (%s)", op.Phase, err, op.Reason)
			}
			l.checkRolledBack(t)
		})
	}
}

// After the ownership commit the move can only finish.
func TestRunMoveAbortAfterCommitRefused(t *testing.T) {
	l := newMoveLab(t)
	l.m.Owners = commitHook{KV: l.owners, after: func() { RequestAbort(l.ops, l.op.ID) }}
	op, err := l.run()
	if err != nil || op.Phase != operation.Succeeded {
		t.Fatalf("phase %s %v", op.Phase, err)
	}
	if o, _, _ := LoadOwnership(l.owners, "data"); o.Owner != "node-b" || l.src.Exists("data") {
		t.Errorf("committed move not finished: %+v", o)
	}
	if _, err := RequestAbort(l.ops, l.op.ID); !errors.Is(err, operation.ErrPhaseChanged) {
		t.Errorf("abort of a finished move: %v", err)
	}
}

func TestRunMoveFailureLeavesSource(t *testing.T) {
	l := newMoveLab(t)
	l.m.Repl = fnReplicator{fn: func(context.Context, string, string) error { return errors.New("link down") }}
	op, _ := l.run()
	if op.Phase != operation.Failed {
		t.Fatalf("phase %s", op.Phase)
	}
	l.checkRolledBack(t)
}

type hookSnap struct {
	DirSnapshotter
	fn func()
}

func (h hookSnap) Snapshot(ctx context.Context, src, snap string) error {
	h.fn()
	return h.DirSnapshotter.Snapshot(ctx, src, snap)
}

type hookVer struct {
	TreeVerifier
	fn func()
}

func (h hookVer) Digest(ctx context.Context, p string) (string, error) {
	h.fn()
	return h.TreeVerifier.Digest(ctx, p)
}

// commitHook runs after once the ownership record changes owner.
type commitHook struct {
	store.KV
	after func()
}

func (c commitHook) Put(key string, val []byte, rev int64) (int64, error) {
	r, err := c.KV.Put(key, val, rev)
	if err == nil && rev > 0 && c.after != nil {
		c.after()
	}
	return r, err
}
