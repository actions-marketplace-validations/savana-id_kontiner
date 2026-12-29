package volume

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/store"
	"golang.org/x/sys/unix"
)

// moveSteps runs one move as the two agents and the master do, up to stop.
type moveSteps struct {
	t        *testing.T
	b        BtrfsStream
	src, dst Store
	kv       store.KV
}

func newSteps(t *testing.T, fail string) *moveSteps {
	b := fakeStream(t, fail)
	m := &moveSteps{t: t, b: b, kv: store.NewMemKV(), src: NewStore(t.TempDir(), BtrfsSubvolumer{Binary: b.Binary}), dst: NewStore(t.TempDir(), BtrfsSubvolumer{Binary: b.Binary})}
	seedVolume(t, m.src, "data", "node-a", "hello")
	if err := os.WriteFile(filepath.Join(m.src.Path("data"), "script"), []byte("#!/bin/sh\n"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nowhere", filepath.Join(m.src.Path("data"), "link")); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *moveSteps) snap() Snapshotter {
	return BtrfsSnapshotter{BtrfsSubvolumer{Binary: m.b.Binary}}
}

func (m *moveSteps) copy(op string) error {
	ctx := context.Background()
	snap, err := m.src.StartSend(ctx, m.snap(), "data", op)
	if err != nil {
		return err
	}
	staging, base, err := m.dst.StartReceive(ctx, "data", op)
	if err != nil {
		return err
	}
	if err := (BtrfsReplicator{Stream: m.b, Channel: func(ctx context.Context, r io.Reader, _, _ string) error {
		return m.b.ReceiveInto(ctx, r, staging, base)
	}}).Replicate(ctx, snap, staging); err != nil {
		return err
	}
	a, err := DigestVolume(ctx, snap, nil)
	if err != nil {
		return err
	}
	b, err := DigestVolume(ctx, staging, nil)
	if err != nil {
		return err
	}
	if a != b {
		return ErrVerifyMismatch
	}
	return nil
}

func TestMoveInSteps(t *testing.T) {
	m := newSteps(t, "")
	ctx := context.Background()
	v, size, err := m.src.CheckSource(ctx, "data")
	if err != nil || size <= 0 || v.Generation != 1 {
		t.Fatal(v, size, err)
	}
	if free, err := m.dst.CheckDestination("data"); err != nil || free <= 0 {
		t.Fatal(free, err)
	}
	from, to := Ownership{"node-a", 1}, Ownership{"node-b", 2}
	for range 2 { // each step can be repeated
		if err := EnsureOwnership(m.kv, "data", from); err != nil {
			t.Fatal(err)
		}
		if err := m.copy("op1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.src.Reserve("data", "an-instance"); !errors.Is(err, ErrWriterHeld) {
		t.Errorf("the source can be written while it is sent: %v", err)
	}
	for range 2 {
		if err := m.dst.Install("data", "op1", "node-b", v.ID, 2, v); err != nil {
			t.Fatal(err)
		}
	}
	running := func(op string) bool { return op == "op1" }
	reconcile := func(s Store, node string, running func(string) bool) []Cleanup {
		t.Helper()
		c, err := s.ReconcileMoves(ctx, node, KVOwners(m.kv), m.snap(), running)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := reconcile(m.dst, "node-b", running); len(c) != 1 || !c[0].Moving || !m.dst.Exists("data") {
		t.Errorf("the copy of a running move: %+v", c)
	}
	for range 2 {
		if err := SwitchOwnership(m.kv, "data", from, to); err != nil {
			t.Fatal(err)
		}
		if err := m.dst.ConfirmMove("data", 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := SwitchOwnership(m.kv, "data", from, Ownership{"node-c", 2}); !errors.Is(err, ErrOwnershipConflict) {
		t.Errorf("a second move committed: %v", err)
	}
	if err := EnsureOwnership(m.kv, "data", from); !errors.Is(err, ErrNotOwner) {
		t.Errorf("moved from a node that does not own it: %v", err)
	}
	idle := func(string) bool { return false }
	reconcile(m.dst, "node-b", idle)
	reconcile(m.src, "node-a", idle)
	if m.src.Exists("data") || readFile(t, m.dst, "data") != "hello" {
		t.Error("after the move the volume is not only on the destination")
	}
	if got, err := m.dst.Get("data"); err != nil || got.ID != v.ID || got.PendingMove != "" || got.Generation != 2 || !got.CreatedAt.Equal(v.CreatedAt) {
		t.Errorf("%+v %v", got, err)
	}
	ents, _ := os.ReadDir(filepath.Join(m.dst.root, "data"))
	if len(ents) != 2 {
		t.Errorf("left on the destination: %v", ents)
	}
}

func TestMoveGivenUp(t *testing.T) {
	ctx := context.Background()
	for _, fail := range []string{"send", "receive", "snapshot", "snapshot-partial"} {
		t.Run(fail, func(t *testing.T) {
			m := newSteps(t, fail)
			if err := EnsureOwnership(m.kv, "data", Ownership{"node-a", 1}); err != nil {
				t.Fatal(err)
			}
			if err := m.copy("op1"); err == nil {
				t.Fatal("copied")
			}
			t.Setenv("FAKE_FAIL", "")
			if err := m.copy("op1"); err != nil {
				t.Fatalf("a second attempt: %v", err)
			}
			for range 2 {
				if err := m.src.EndSend(ctx, m.snap(), "data", "op1"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.dst.ReconcileMoves(ctx, "node-b", KVOwners(m.kv), m.snap(), func(string) bool { return false }); err != nil {
				t.Fatal(err)
			}
			if _, err := m.dst.CheckDestination("data"); err != nil {
				t.Errorf("not ready for a later move: %v", err)
			}
			if err := m.src.Reserve("data", "again"); err != nil || readFile(t, m.src, "data") != "hello" {
				t.Errorf("the source is not usable: %v", err)
			}
			if err := m.src.EndSend(ctx, m.snap(), "data", "op1"); err != nil {
				t.Fatal(err)
			}
			if w, _ := m.src.Writer("data"); w != "again" {
				t.Errorf("the hold of an instance was released: %q", w)
			}
		})
	}
}

func TestMoveNeedsTheVolumeFree(t *testing.T) {
	m := newSteps(t, "")
	if err := m.src.Reserve("data", "shop-web-1"); err != nil {
		t.Fatal(err)
	}
	if err := m.copy("op1"); !errors.Is(err, ErrWriterHeld) {
		t.Errorf("copied a volume in use: %v", err)
	}
	seedVolume(t, m.dst, "data", "node-b", "another")
	if _, err := m.dst.CheckDestination("data"); !errors.Is(err, ErrDestExists) {
		t.Errorf("over another volume: %v", err)
	}
	if _, _, err := m.dst.StartReceive(context.Background(), "data", "op1"); !errors.Is(err, ErrDestExists) {
		t.Errorf("over another volume: %v", err)
	}
	if err := m.dst.Install("data", "op1", "node-b", "x", 2, Volume{}); !errors.Is(err, ErrDestExists) || readFile(t, m.dst, "data") != "another" {
		t.Errorf("over another volume: %v", err)
	}
}

// Every difference that a program can see changes the digest.
func TestDigestVolume(t *testing.T) {
	build := func(change func(dir string)) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(dir, "sub"), 0o700)
		os.WriteFile(filepath.Join(dir, "sub", "a"), []byte("one"), 0o600)
		os.Symlink("a", filepath.Join(dir, "sub", "l"))
		_ = unix.Mkfifo(filepath.Join(dir, "pipe"), 0o600) // must not block
		if change != nil {
			change(dir)
		}
		var n int64
		d, err := DigestVolume(context.Background(), dir, func(i int64) { n += i })
		if err != nil || n == 0 {
			t.Fatal(d, n, err)
		}
		return d
	}
	base := build(nil)
	if build(nil) != base {
		t.Fatal("not the same for the same volume")
	}
	xattr := true
	for what, change := range map[string]func(string){
		"content": func(d string) { os.WriteFile(filepath.Join(d, "sub", "a"), []byte("two"), 0o600) },
		"mode":    func(d string) { os.Chmod(filepath.Join(d, "sub", "a"), 0o640) },
		"dirmode": func(d string) { os.Chmod(filepath.Join(d, "sub"), 0o711) },
		"name":    func(d string) { os.Rename(filepath.Join(d, "sub", "a"), filepath.Join(d, "sub", "b")) },
		"empty":   func(d string) { os.Mkdir(filepath.Join(d, "new"), 0o700) },
		"link":    func(d string) { os.Remove(filepath.Join(d, "sub", "l")); os.Symlink("b", filepath.Join(d, "sub", "l")) },
		"attribute": func(d string) {
			xattr = unix.Setxattr(filepath.Join(d, "sub", "a"), "user.x", []byte("1"), 0) == nil
		},
	} {
		if build(change) == base && (what != "attribute" || xattr) {
			t.Errorf("%s: the digest is the same", what)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := DigestVolume(ctx, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Errorf("cancelled: %v", err)
	}
}

// Between StartReceive and the stream, which waits for the source, a cleanup
// leaves the volume's directory alone, though it holds no data yet.
func TestReconcileKeepsStartedReceive(t *testing.T) {
	m := newSteps(t, "")
	ctx := context.Background()
	if err := EnsureOwnership(m.kv, "data", Ownership{"node-a", 1}); err != nil {
		t.Fatal(err)
	}
	snap, err := m.src.StartSend(ctx, m.snap(), "data", "op1")
	if err != nil {
		t.Fatal(err)
	}
	reconcile := func(running bool) {
		t.Helper()
		if _, err := m.dst.ReconcileMoves(ctx, "node-b", KVOwners(m.kv), m.snap(), func(string) bool { return running }); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // the second is without what the first left
		staging, base, err := m.dst.StartReceive(ctx, "data", "op1")
		if err != nil {
			t.Fatal(err)
		}
		reconcile(true)
		if err := (BtrfsReplicator{Stream: m.b, Channel: func(ctx context.Context, r io.Reader, _, _ string) error {
			return m.b.ReceiveInto(ctx, r, staging, base)
		}}).Replicate(ctx, snap, staging); err != nil {
			t.Fatal(err)
		}
	}
	// One that never got its stream is a leftover once the move is over.
	if _, _, err := m.dst.StartReceive(ctx, "data", "op1"); err != nil {
		t.Fatal(err)
	}
	reconcile(false)
	if _, err := m.dst.CheckDestination("data"); err != nil {
		t.Errorf("left on the destination: %v", err)
	}
}
