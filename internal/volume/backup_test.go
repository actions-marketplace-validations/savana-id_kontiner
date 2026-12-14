package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBackupRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	seedVolume(t, src, "data", "node-a", "payload")
	origID, err := src.Get("data")
	if err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(t.TempDir(), "backup")

	bt := NewBackupTool(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{})
	if err := bt.Backup(ctx, src, "data", backupDir); err != nil {
		t.Fatalf("Backup: %v", err)
	}

	// Restore into a different store (as on a recovery node).
	dst := NewStore(t.TempDir(), DirSubvolumer{})
	v, err := bt.Restore(ctx, dst, backupDir, "node-b")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if v.Name != "data" || v.OwnerNode != "node-b" {
		t.Errorf("restored meta = %+v", v)
	}
	if v.ID == origID.ID {
		t.Error("restore should assign a new volume ID, not reuse the manifest's")
	}
	if v.Generation != 1 {
		t.Errorf("restored generation = %d, want 1", v.Generation)
	}
	b, err := os.ReadFile(filepath.Join(dst.Path("data"), "file.txt"))
	if err != nil || string(b) != "payload" {
		t.Errorf("restored data = %q, %v; want payload", b, err)
	}
}

func TestRestoreDetectsCorruption(t *testing.T) {
	ctx := context.Background()
	src := NewStore(t.TempDir(), DirSubvolumer{})
	seedVolume(t, src, "data", "node-a", "payload")
	backupDir := filepath.Join(t.TempDir(), "backup")

	bt := NewBackupTool(DirSnapshotter{}, CopyReplicator{}, TreeVerifier{})
	if err := bt.Backup(ctx, src, "data", backupDir); err != nil {
		t.Fatal(err)
	}
	// Corrupt the backed-up data after the manifest digest was recorded.
	if err := os.WriteFile(filepath.Join(backupDir, "data", "file.txt"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}

	dst := NewStore(t.TempDir(), DirSubvolumer{})
	if _, err := bt.Restore(ctx, dst, backupDir, "node-b"); !errors.Is(err, ErrBackupCorrupt) {
		t.Errorf("err = %v, want ErrBackupCorrupt", err)
	}
	if dst.Exists("data") {
		t.Error("a corrupt restore must not leave a half-restored volume")
	}
}
