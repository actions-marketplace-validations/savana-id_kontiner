package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestFileKVSurvivesRestartWithoutEpochBump(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "kv.json")
	kv, err := OpenFileKV(path)
	if err != nil {
		t.Fatal(err)
	}
	r1, _ := kv.Put("nodes/a", []byte("A"), 0)
	if _, err := kv.Put("nodes/b", []byte("B"), 0); err != nil {
		t.Fatal(err)
	}
	if err := kv.Delete("nodes/b", -1); err != nil {
		t.Fatal(err)
	}
	epoch := kv.Epoch()
	kv.Close()

	again, err := OpenFileKV(path)
	if err != nil {
		t.Fatal(err)
	}
	it, err := again.Get("nodes/a")
	if err != nil || string(it.Value) != "A" || it.Revision != r1 {
		t.Fatalf("after restart: %+v %v", it, err)
	}
	if _, err := again.Get("nodes/b"); !errors.Is(err, ErrNotFound) {
		t.Error("deleted key came back")
	}
	if again.Epoch() != epoch {
		t.Errorf("restart bumped epoch %d → %d", epoch, again.Epoch())
	}
	// CAS continues from the persisted revision.
	if _, err := again.Put("nodes/a", []byte("A2"), r1); err != nil {
		t.Errorf("CAS after restart: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("state file mode %v", info.Mode().Perm())
	}
}

func TestFileKVFailedWriteNotPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kv.json")
	kv, _ := OpenFileKV(path)
	kv.Put("k", []byte("v"), 0)
	if _, err := kv.Put("k", []byte("x"), 0); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	kv.Close()
	again, _ := OpenFileKV(path)
	if it, _ := again.Get("k"); string(it.Value) != "v" {
		t.Errorf("value = %q", it.Value)
	}
}

func TestFileKVRejectsCorruptState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kv.json")
	kv, _ := OpenFileKV(path)
	kv.Put("k", []byte("v"), 0)
	b, _ := os.ReadFile(path)
	b[len(b)/2] ^= 0x01
	os.WriteFile(path, b, 0o600)
	if _, err := OpenFileKV(path); err == nil {
		t.Error("corrupt state loaded")
	}
}

func TestRestoreStillBumpsEpoch(t *testing.T) {
	m := NewMemKV()
	m.Put("k", []byte("v"), 0)
	path := filepath.Join(t.TempDir(), "s")
	f, _ := os.Create(path)
	m.Snapshot(f)
	f.Close()
	r := NewMemKV()
	f, _ = os.Open(path)
	defer f.Close()
	if err := r.Restore(f); err != nil || r.Epoch() != m.Epoch()+1 {
		t.Errorf("restore epoch %d (from %d) err %v", r.Epoch(), m.Epoch(), err)
	}
}

func TestFileKVSingleWriter(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	a, err := OpenFileKV(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileKV(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("second writer opened the state: %v", err)
	}
	a.Close()
	b, err := OpenFileKV(p)
	if err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	b.Close()
}

func TestBackupAndRestoreFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	kv, _ := OpenFileKV(p)
	kv.Put("nodes/a", []byte("v1"), 0)
	// Backup while the master holds the state.
	var backup bytes.Buffer
	if err := BackupFile(p, &backup); err != nil {
		t.Fatal(err)
	}
	kv.Put("nodes/b", []byte("later"), 0)
	if _, err := RestoreFile(p, bytes.NewReader(backup.Bytes())); !errors.Is(err, ErrLocked) {
		t.Fatalf("restore while running: %v", err)
	}
	kv.Close()

	// A corrupted backup is refused and leaves the state untouched.
	bad := bytes.Replace(backup.Bytes(), []byte("djE="), []byte("djI="), 1) // base64 "v1" -> "v2"
	if _, err := RestoreFile(p, bytes.NewReader(bad)); !errors.Is(err, ErrSnapshotCorrupt) {
		t.Fatalf("corrupt backup: %v", err)
	}
	epoch1, err := RestoreFile(p, bytes.NewReader(backup.Bytes()))
	if err != nil || epoch1 != 1 {
		t.Fatalf("restore: epoch %d %v", epoch1, err)
	}
	// Restoring the same backup again still moves the epoch forward.
	epoch2, _ := RestoreFile(p, bytes.NewReader(backup.Bytes()))
	if epoch2 != 2 {
		t.Errorf("second restore epoch = %d, want 2", epoch2)
	}
	kv, err = OpenFileKV(p)
	if err != nil {
		t.Fatal(err)
	}
	defer kv.Close()
	if _, err := kv.Get("nodes/b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("state after the backup survived restore")
	}
	if it, err := kv.Get("nodes/a"); err != nil || string(it.Value) != "v1" || kv.Epoch() != 2 {
		t.Errorf("restored: %q %v epoch %d", it.Value, err, kv.Epoch())
	}
	// Corrupt backup file itself is refused by BackupFile too.
	os.WriteFile(p, bad, 0o600)
	if err := BackupFile(p, io.Discard); err == nil {
		t.Errorf("backup of a corrupt state succeeded")
	}
}
