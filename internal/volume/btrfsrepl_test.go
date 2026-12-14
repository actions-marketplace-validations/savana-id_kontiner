package volume

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// fakeBtrfs stands in for the btrfs tool: send is tar of the snapshot,
// receive untars, snapshots copy, subvolumes are directories. FAKE_FAIL
// makes one subcommand fail.
const fakeBtrfs = `#!/bin/sh
case "$1 $2" in
"send -q") [ "$FAKE_FAIL" = send ] && { echo "ERROR: send ioctl failed" >&2; head -c 100 /dev/zero; exit 1; }
  exec tar -C "$(dirname "$3")" -cf - "$(basename "$3")" ;;
"receive -e") [ "$FAKE_FAIL" = receive ] && { cat >/dev/null; echo "ERROR: no space left" >&2; exit 1; }
  exec tar -C "$3" -xf - ;;
"subvolume snapshot") if [ "$3" = -r ]; then exec cp -a "$4" "$5"; fi
  [ "$FAKE_FAIL" = snapshot ] && { echo "ERROR: writable snapshot" >&2; exit 1; }
  [ "$FAKE_FAIL" = snapshot-partial ] && { cp -a "$3" "$4"; echo "ERROR: interrupted" >&2; exit 1; }
  exec cp -a "$3" "$4" ;;
"subvolume delete") exec rm -rf "$3" ;;
"subvolume create") exec mkdir -p "$3" ;;
esac
echo "fake btrfs: unexpected $*" >&2; exit 2
`

func fakeStream(t *testing.T, fail string) BtrfsStream {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "btrfs")
	if err := os.WriteFile(bin, []byte(fakeBtrfs), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_FAIL", fail)
	return BtrfsStream{Binary: bin}
}

func btrfsMover(b BtrfsStream, kv store.KV) *Mover {
	return NewMover(BtrfsSnapshotter{BtrfsSubvolumer{Binary: b.Binary}}, BtrfsReplicator{Stream: b, Channel: LocalChannel(b)}, TreeVerifier{}, kv)
}

func TestBtrfsReplicatorMove(t *testing.T) {
	b := fakeStream(t, "")
	ctx := context.Background()
	src := NewStore(t.TempDir(), BtrfsSubvolumer{Binary: b.Binary})
	dst := NewStore(t.TempDir(), BtrfsSubvolumer{Binary: b.Binary})
	seedVolume(t, src, "data", "node-a", "hello")
	os.MkdirAll(filepath.Join(src.Path("data"), "sub"), 0o700)
	os.WriteFile(filepath.Join(src.Path("data"), "sub", "x"), []byte("nested"), 0o600)

	o, err := btrfsMover(b, store.NewMemKV()).Move(ctx, "data", src, dst, "node-a", "node-b", "op1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.Owner != "node-b" || readFile(t, dst, "data") != "hello" {
		t.Errorf("moved: %+v", o)
	}
	if b, _ := os.ReadFile(filepath.Join(dst.Path("data"), "sub", "x")); string(b) != "nested" {
		t.Errorf("nested file: %q", b)
	}
	ents, _ := os.ReadDir(filepath.Join(dst.root, "data"))
	for _, e := range ents {
		if e.Name() != "data" && e.Name() != "volume.json" {
			t.Errorf("leftover on destination: %s", e.Name())
		}
	}
}

// A failure on either side ends the move Failed with the tool's message,
// the source intact and nothing left on the destination.
func TestBtrfsReplicatorFailures(t *testing.T) {
	for _, fail := range []string{"send", "receive", "snapshot"} {
		t.Run(fail, func(t *testing.T) {
			b := fakeStream(t, fail)
			kv := store.NewMemKV()
			l := &moveLab{src: NewStore(t.TempDir(), BtrfsSubvolumer{Binary: b.Binary}),
				dst: NewStore(t.TempDir(), BtrfsSubvolumer{Binary: b.Binary}), ops: operation.NewStore(kv), owners: kv}
			seedVolume(t, l.src, "data", "node-a", "hello")
			l.m = btrfsMover(b, kv)
			tgt, also := MoveTargets("shop/db", []string{"data"})
			l.op, _ = l.ops.CreateRequest(operation.Request{Type: "volume-move", Target: tgt, Also: also})
			op, err := l.run()
			first := map[string]string{"send": "send: ", "receive": "receive: ", "snapshot": "receive: "}[fail]
			if err != nil || op.Phase != operation.Failed || !strings.Contains(op.Reason, "ERROR") ||
				!strings.HasPrefix(op.Reason, "replicate: "+first) {
				t.Fatalf("phase %s %v reason %q", op.Phase, err, op.Reason)
			}
			l.checkRolledBack(t)
		})
	}
}

// When the receiver gives up, the sender is stopped instead of blocking on
// a pipe nobody reads.
func TestReplicateReceiverGivesUp(t *testing.T) {
	b := fakeStream(t, "")
	snap := filepath.Join(t.TempDir(), "snap")
	os.MkdirAll(snap, 0o700)
	os.WriteFile(filepath.Join(snap, "big"), make([]byte, 4<<20), 0o600)
	r := BtrfsReplicator{Stream: b, Channel: func(ctx context.Context, rd io.Reader, _, _ string) error {
		io.CopyN(io.Discard, rd, 512)
		return errors.New("link down")
	}}
	err := r.Replicate(context.Background(), snap, filepath.Join(t.TempDir(), "staging"))
	if err == nil || !strings.Contains(err.Error(), "link down") {
		t.Errorf("err = %v", err)
	}
}

func TestReceiveRejectsBadName(t *testing.T) {
	for _, n := range []string{"", "..", "a/b"} {
		if err := (BtrfsStream{}).ReceiveInto(context.Background(), strings.NewReader(""), filepath.Join(t.TempDir(), "s"), n); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}

// The receive directory of a running move is the move's, not a leftover.
func TestReconcileKeepsRunningReceive(t *testing.T) {
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	recv := filepath.Join(dst.root, "data", "staging-op9.recv")
	os.MkdirAll(recv, 0o700)
	dst.ReconcileMoves(context.Background(), "node-b", KVOwners(store.NewMemKV()), DirSnapshotter{}, func(op string) bool { return op == "op9" })
	if _, err := os.Stat(recv); err != nil {
		t.Error("receive dir of a running move removed")
	}
	dst.ReconcileMoves(context.Background(), "node-b", KVOwners(store.NewMemKV()), DirSnapshotter{}, inactive)
	if _, err := os.Stat(recv); !os.IsNotExist(err) {
		t.Error("receive dir of a finished move kept")
	}
}

// The receiving side cleans up after itself: on another host the mover
// cannot reach in and remove a partial copy.
func TestReceiveIntoLeavesNothingOnFailure(t *testing.T) {
	for _, fail := range []string{"receive", "snapshot", "snapshot-partial"} {
		t.Run(fail, func(t *testing.T) {
			ok := fakeStream(t, "")
			snap := filepath.Join(t.TempDir(), "snap-move-op1")
			os.MkdirAll(snap, 0o700)
			os.WriteFile(filepath.Join(snap, "f"), []byte("x"), 0o600)
			pr, pw := io.Pipe()
			go func() { pw.CloseWithError(ok.Send(context.Background(), snap, pw)) }()
			bad := fakeStream(t, fail)
			dir := t.TempDir()
			if err := bad.ReceiveInto(context.Background(), pr, filepath.Join(dir, "staging-op1"), "snap-move-op1"); err == nil {
				t.Fatal("expected failure")
			}
			pr.Close()
			if ents, _ := os.ReadDir(dir); len(ents) != 0 {
				t.Errorf("left on the destination: %v", ents)
			}
		})
	}
}
