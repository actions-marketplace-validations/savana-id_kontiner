package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ErrBackupCorrupt means a restored copy did not match the digest recorded at
// backup time.
var ErrBackupCorrupt = errors.New("backup: restored data does not match recorded digest")

// backupManifest records a volume's metadata and a content digest alongside its
// backed-up data, so a restore can verify integrity.
type backupManifest struct {
	Volume Volume `json:"volume"`
	Digest string `json:"digest"`
}

// BackupTool backs up and restores volumes using the same snapshot/replicate/
// verify interfaces as moves, so it works on Btrfs hosts and in tests alike.
type BackupTool struct {
	Snap Snapshotter
	Repl Replicator
	Ver  Verifier
}

// NewBackupTool returns a backup tool.
func NewBackupTool(snap Snapshotter, repl Replicator, ver Verifier) *BackupTool {
	return &BackupTool{Snap: snap, Repl: repl, Ver: ver}
}

func (s Store) backupSnapPath(name string) string {
	return filepath.Join(s.root, name, "snap-backup")
}

// Backup writes a verifiable copy of volume name under backupDir: a read-only
// snapshot replicated to backupDir/data, plus a manifest with the volume's
// metadata and a content digest.
func (bt *BackupTool) Backup(ctx context.Context, s Store, name, backupDir string) error {
	if !s.Exists(name) {
		return fmt.Errorf("volume %q not found", name)
	}
	meta, err := s.Get(name)
	if err != nil {
		return err
	}
	snapPath := s.backupSnapPath(name)
	if err := bt.Snap.Snapshot(ctx, s.Path(name), snapPath); err != nil {
		_ = bt.Snap.DeleteSnapshot(ctx, snapPath)
		return fmt.Errorf("snapshot: %w", err)
	}
	defer func() { _ = bt.Snap.DeleteSnapshot(ctx, snapPath) }()

	dataDir := filepath.Join(backupDir, "data")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	if err := bt.Repl.Replicate(ctx, snapPath, dataDir); err != nil {
		return fmt.Errorf("replicate: %w", err)
	}
	digest, err := bt.Ver.Digest(ctx, dataDir)
	if err != nil {
		return err
	}
	man := backupManifest{Volume: meta, Digest: digest}
	b, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(backupDir, "manifest.json"), append(b, '\n'), 0o600)
}

// Restore recreates a volume from backupDir, owned by ownerNode, verifying the
// restored data against the manifest digest. It fails if a volume of the same
// name already exists.
func (bt *BackupTool) Restore(ctx context.Context, s Store, backupDir, ownerNode string) (Volume, error) {
	b, err := os.ReadFile(filepath.Join(backupDir, "manifest.json"))
	if err != nil {
		return Volume{}, err
	}
	var man backupManifest
	if err := json.Unmarshal(b, &man); err != nil {
		return Volume{}, err
	}
	name := man.Volume.Name
	if err := ValidateName(name); err != nil {
		return Volume{}, err
	}
	if s.Exists(name) {
		return Volume{}, fmt.Errorf("volume %q already exists", name)
	}
	if err := os.MkdirAll(filepath.Join(s.root, name), 0o700); err != nil {
		return Volume{}, err
	}
	if err := bt.Repl.Replicate(ctx, filepath.Join(backupDir, "data"), s.Path(name)); err != nil {
		_ = os.RemoveAll(filepath.Join(s.root, name))
		return Volume{}, fmt.Errorf("replicate: %w", err)
	}
	digest, err := bt.Ver.Digest(ctx, s.Path(name))
	if err != nil {
		_ = os.RemoveAll(filepath.Join(s.root, name))
		return Volume{}, err
	}
	if digest != man.Digest {
		_ = os.RemoveAll(filepath.Join(s.root, name))
		return Volume{}, ErrBackupCorrupt
	}
	// Restore as a new volume: a fresh ID and generation, so the restored copy
	// is a distinct object from the original (which may still exist elsewhere),
	// per DESIGN. The name and creation time are taken anew.
	id, err := newID()
	if err != nil {
		_ = os.RemoveAll(filepath.Join(s.root, name))
		return Volume{}, err
	}
	v := Volume{
		Name:       name,
		ID:         id,
		OwnerNode:  ownerNode,
		Generation: 1,
		CreatedAt:  time.Now().UTC(),
	}
	if err := s.writeMeta(v); err != nil {
		_ = os.RemoveAll(filepath.Join(s.root, name))
		return Volume{}, err
	}
	return v, nil
}
