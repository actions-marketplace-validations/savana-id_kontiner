package volume

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

const btrfsMagic = 0x9123683E

// TestBtrfsMoveSmoke moves a volume between two stores with the real btrfs
// tool: read-only snapshot, send | receive, writable copy, verify, commit.
// Run as root with KONTINER_RUNC_SMOKE=1 and KONTINER_SMOKE_DIR on Btrfs.
func TestBtrfsMoveSmoke(t *testing.T) {
	if os.Getenv("KONTINER_RUNC_SMOKE") != "1" || os.Geteuid() != 0 {
		t.Skip("set KONTINER_RUNC_SMOKE=1 and run as root")
	}
	base := os.Getenv("KONTINER_SMOKE_DIR")
	if base == "" {
		t.Skip("set KONTINER_SMOKE_DIR to a directory on Btrfs")
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(base, &fs); err != nil || fs.Type != btrfsMagic {
		t.Fatalf("%s is not on Btrfs", base)
	}
	if _, err := exec.LookPath("btrfs"); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "move-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("work dir %s", dir)
	ctx := context.Background()
	sv := BtrfsSubvolumer{}
	stream := BtrfsStream{}
	t.Cleanup(func() { cleanupSubvolumes(t, dir) })
	newMover := func(kv store.KV) *Mover {
		return NewMover(BtrfsSnapshotter{sv}, BtrfsReplicator{Stream: stream, Channel: LocalChannel(stream)}, TreeVerifier{}, kv)
	}
	seed := func(s Store) {
		seedVolume(t, s, "data", "node-a", "hello")
		big := make([]byte, 8<<20)
		for i := range big {
			big[i] = byte(i * 7)
		}
		os.MkdirAll(filepath.Join(s.Path("data"), "db"), 0o750)
		os.WriteFile(filepath.Join(s.Path("data"), "db", "pages"), big, 0o640)
		os.Symlink("db/pages", filepath.Join(s.Path("data"), "current"))
		os.Chown(filepath.Join(s.Path("data"), "db", "pages"), 100999, 100999)
	}

	t.Run("move", func(t *testing.T) {
		src := NewStore(filepath.Join(dir, "a"), sv)
		dst := NewStore(filepath.Join(dir, "b"), sv)
		seed(src)
		want, _ := TreeVerifier{}.Digest(ctx, src.Path("data"))
		o, err := newMover(store.NewMemKV()).Move(ctx, "data", src, dst, "node-a", "node-b", "op1", func(s string) { t.Log(s) })
		if err != nil {
			t.Fatal(err)
		}
		got, _ := TreeVerifier{}.Digest(ctx, dst.Path("data"))
		if o.Owner != "node-b" || got != want || src.Exists("data") {
			t.Fatalf("owner %s digest match %v source left %v", o.Owner, got == want, src.Exists("data"))
		}
		// The moved copy is a writable subvolume, owners preserved.
		out, err := exec.Command("btrfs", "property", "get", "-ts", dst.Path("data"), "ro").CombinedOutput()
		if err != nil || string(out) != "ro=false\n" {
			t.Errorf("destination ro: %q %v", out, err)
		}
		if err := os.WriteFile(filepath.Join(dst.Path("data"), "after"), []byte("x"), 0o600); err != nil {
			t.Errorf("destination not writable: %v", err)
		}
		var st syscall.Stat_t
		if syscall.Lstat(filepath.Join(dst.Path("data"), "db", "pages"), &st); st.Uid != 100999 {
			t.Errorf("owner = %d, want 100999", st.Uid)
		}
		assertOnly(t, filepath.Join(dir, "b", "data"), "data", "volume.json")
	})

	t.Run("abort mid-transfer", func(t *testing.T) {
		kv := store.NewMemKV()
		src := NewStore(filepath.Join(dir, "c"), sv)
		dst := NewStore(filepath.Join(dir, "d"), sv)
		seed(src)
		ops := operation.NewStore(kv)
		tgt, also := MoveTargets("shop/db", []string{"data"})
		op, _ := ops.CreateRequest(operation.Request{Type: "volume-move", Target: tgt, Also: also})
		m := newMover(kv)
		m.Ver = hookVer{TreeVerifier{}, func() { RequestAbort(ops, op.ID) }}
		res, err := m.RunMove(ctx, ops, op.ID, "data", src, dst, "node-a", "node-b")
		if err != nil || res.Phase != operation.Aborted {
			t.Fatalf("%s %v %s", res.Phase, err, res.Reason)
		}
		if b, _ := os.ReadFile(filepath.Join(src.Path("data"), "file.txt")); string(b) != "hello" {
			t.Error("source changed")
		}
		if w, _ := src.Writer("data"); w != "" {
			t.Errorf("source held by %q", w)
		}
		if _, err := os.Stat(filepath.Join(dir, "d", "data")); !os.IsNotExist(err) {
			t.Error("destination leftovers after abort")
		}
		assertOnly(t, filepath.Join(dir, "c", "data"), "data", "volume.json")
	})
}

func assertOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		ok := false
		for _, n := range names {
			ok = ok || e.Name() == n
		}
		if !ok {
			t.Errorf("leftover %s in %s", e.Name(), dir)
		}
	}
}

// cleanupSubvolumes deletes every subvolume below dir, then dir.
func cleanupSubvolumes(t *testing.T, dir string) {
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.IsDir() {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Ino == 256 && p != dir {
				exec.Command("btrfs", "subvolume", "delete", p).Run()
				return filepath.SkipDir
			}
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		t.Logf("cleanup %s: %v", dir, err)
	}
}
