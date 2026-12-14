package volume

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func newStore(t *testing.T) Store {
	t.Helper()
	return NewStore(filepath.Join(t.TempDir(), "volumes"), DirSubvolumer{})
}

func TestCreateGetListDelete(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	v, err := s.Create(ctx, "notes-data", "worker-a")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if v.ID == "" || v.Generation != 1 || v.OwnerNode != "worker-a" {
		t.Errorf("unexpected volume %+v", v)
	}
	if _, err := os.Stat(s.Path("notes-data")); err != nil {
		t.Errorf("volume data dir missing: %v", err)
	}

	got, err := s.Get("notes-data")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != v.ID {
		t.Errorf("Get ID = %s, want %s", got.ID, v.ID)
	}

	if _, err := s.Create(ctx, "cache", "worker-a"); err != nil {
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "cache" || list[1].Name != "notes-data" {
		t.Errorf("List = %+v, want sorted [cache notes-data]", list)
	}

	if err := s.Delete(ctx, "cache"); err != nil {
		t.Fatal(err)
	}
	if s.Exists("cache") {
		t.Error("deleted volume should not exist")
	}
}

func TestCreateDuplicateFails(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, "notes-data", "worker-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "notes-data", "worker-a"); err == nil {
		t.Error("creating a duplicate volume should fail")
	}
}

func TestInvalidName(t *testing.T) {
	s := newStore(t)
	for _, bad := range []string{"", "Notes", "a_b", "-lead", "trail-", "a/b"} {
		if _, err := s.Create(context.Background(), bad, "worker-a"); err == nil {
			t.Errorf("Create(%q) should fail", bad)
		}
	}
}

func TestGetAndDeleteMissing(t *testing.T) {
	s := newStore(t)
	if _, err := s.Get("nope"); err == nil {
		t.Error("Get on missing volume should fail")
	}
	if err := s.Delete(context.Background(), "nope"); err == nil {
		t.Error("Delete on missing volume should fail")
	}
}

// TestDataPersistsAcrossInstances shows that volume data survives instance
// replacement: the data lives under the volumes dir, not the instance rootfs.
func TestDataPersistsAcrossInstances(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, "notes-data", "worker-a"); err != nil {
		t.Fatal(err)
	}

	// Instance 1 writes to the volume via its mount source.
	payload := filepath.Join(s.Path("notes-data"), "db.sqlite")
	if err := os.WriteFile(payload, []byte("rows"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate instance 1 having a disposable rootfs that is discarded.
	inst1 := filepath.Join(t.TempDir(), "inst-1")
	if err := os.MkdirAll(inst1, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(inst1); err != nil {
		t.Fatal(err)
	}

	// Instance 2 bind-mounts the same volume: data is still there.
	b, err := os.ReadFile(payload)
	if err != nil || string(b) != "rows" {
		t.Fatalf("volume data did not persist: %q, %v", b, err)
	}
	m := BindMount(s.Path("notes-data"), "/var/lib/notes", false)
	if m.Source != s.Path("notes-data") || m.Destination != "/var/lib/notes" || m.Type != "bind" {
		t.Errorf("unexpected bind mount %+v", m)
	}
}

func TestBindMountReadOnly(t *testing.T) {
	m := BindMount("/host/vol", "/data", true)
	hasRO := false
	for _, o := range m.Options {
		if o == "ro" {
			hasRO = true
		}
	}
	if !hasRO {
		t.Errorf("expected ro option, got %v", m.Options)
	}
}

func TestBtrfsSubvolumerArgs(t *testing.T) {
	var got [][]string
	sv := BtrfsSubvolumer{Run: func(_ context.Context, name string, args []string) error {
		got = append(got, append([]string{name}, args...))
		return nil
	}}
	ctx := context.Background()
	if err := sv.Create(ctx, "/vol/notes-data/data"); err != nil {
		t.Fatal(err)
	}
	if err := sv.Delete(ctx, "/vol/notes-data/data"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"btrfs", "subvolume", "create", "/vol/notes-data/data"},
		{"btrfs", "subvolume", "delete", "/vol/notes-data/data"},
	}
	if len(got) != 2 {
		t.Fatalf("got %d calls, want 2", len(got))
	}
	for i := range want {
		if join(got[i]) != join(want[i]) {
			t.Errorf("call %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestBtrfsSnapshotterArgs(t *testing.T) {
	var got [][]string
	sn := BtrfsSnapshotter{BtrfsSubvolumer{Run: func(_ context.Context, name string, args []string) error {
		got = append(got, append([]string{name}, args...))
		return nil
	}}}
	ctx := context.Background()
	if err := sn.Snapshot(ctx, "/vol/notes-data/data", "/vol/notes-data/snap-move"); err != nil {
		t.Fatal(err)
	}
	if err := sn.DeleteSnapshot(ctx, "/vol/notes-data/snap-move"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"btrfs", "subvolume", "snapshot", "-r", "/vol/notes-data/data", "/vol/notes-data/snap-move"},
		{"btrfs", "subvolume", "delete", "/vol/notes-data/snap-move"},
	}
	if len(got) != 2 {
		t.Fatalf("got %d calls, want 2", len(got))
	}
	for i := range want {
		if join(got[i]) != join(want[i]) {
			t.Errorf("call %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func join(s []string) string {
	out := ""
	for i, p := range s {
		if i > 0 {
			out += " "
		}
		out += p
	}
	return out
}
