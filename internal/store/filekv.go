package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// FileKV is a MemKV persisted to one file: every successful write saves a
// checksummed snapshot atomically (temp file, fsync, rename), and Open reloads
// it. It lets a single-node master survive restarts until the etcd-backed KV
// replaces it. Writes are serialized; each costs a full snapshot, which is
// fine for the lab-sized state of the MVP.
//
// Only one process may have the file open: OpenFileKV takes an exclusive lock
// on path+".lock" until Close (or process exit), so a second master on the
// same data directory fails instead of silently overwriting the state.
type FileKV struct {
	path   string
	wmu    sync.Mutex
	mem    *MemKV
	unlock func()
}

// ErrLocked means another process holds the state file.
var ErrLocked = errors.New("store: state is in use by another process (is the master running?)")

// OpenFileKV locks and loads path if it exists (keeping its epoch: a restart
// is not a restore) or starts empty.
func OpenFileKV(path string) (*FileKV, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	unlock, err := tryLock(path + ".lock")
	if err != nil {
		return nil, err
	}
	kv := &FileKV{path: path, mem: NewMemKV(), unlock: unlock}
	if err := readSnapshot(path, kv.mem, 0); err != nil {
		unlock()
		return nil, err
	}
	return kv, nil
}

// Close releases the lock. The FileKV must not be used afterwards.
func (f *FileKV) Close() error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	if f.unlock != nil {
		f.unlock()
		f.unlock = nil
	}
	return nil
}

func readSnapshot(path string, into *MemKV, bump int64) error {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	if err := into.load(file, bump); err != nil {
		return fmt.Errorf("store: load %s: %w", path, err)
	}
	return nil
}

// BackupFile copies the state file at path to w after verifying its checksum.
// It needs no lock: the file is only ever replaced by an atomic rename, so it
// is always a complete snapshot, and the copy can be taken while the master
// runs.
func BackupFile(path string, w io.Writer) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := NewMemKV().load(bytes.NewReader(raw), 0); err != nil {
		return fmt.Errorf("store: %s is not a valid snapshot: %w", path, err)
	}
	_, err = w.Write(raw)
	return err
}

// RestoreFile replaces the state at path with the snapshot in r. It refuses
// while the state is open (ErrLocked), verifies the checksum, and bumps the
// control-plane epoch like Restore, so assignments issued before the restore
// are recognizably stale. It returns the new epoch.
func RestoreFile(path string, r io.Reader) (int64, error) {
	kv, err := OpenFileKV(path)
	if err != nil {
		return 0, err
	}
	defer kv.Close()
	fresh := NewMemKV()
	if err := fresh.Restore(r); err != nil {
		return 0, err
	}
	// The epoch only moves forward: above both the snapshot's and the state
	// being replaced (which may have been restored since the backup).
	fresh.mu.Lock()
	if cur := kv.mem.Epoch(); fresh.epoch <= cur {
		fresh.epoch = cur + 1
	}
	fresh.mu.Unlock()
	kv.wmu.Lock()
	defer kv.wmu.Unlock()
	kv.mem = fresh
	return fresh.Epoch(), kv.save()
}

// Get implements KV.
func (f *FileKV) Get(key string) (Item, error) { return f.mem.Get(key) }

// List implements KV.
func (f *FileKV) List(prefix string) (map[string]Item, error) { return f.mem.List(prefix) }

// Epoch returns the control-plane epoch.
func (f *FileKV) Epoch() int64 { return f.mem.Epoch() }

// Put implements KV and persists before returning.
func (f *FileKV) Put(key string, value []byte, expectedRev int64) (int64, error) {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	rev, err := f.mem.Put(key, value, expectedRev)
	if err != nil {
		return 0, err
	}
	return rev, f.save()
}

// Delete implements KV and persists before returning.
func (f *FileKV) Delete(key string, expectedRev int64) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	if err := f.mem.Delete(key, expectedRev); err != nil {
		return err
	}
	return f.save()
}

func (f *FileKV) save() error {
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".kv-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := f.mem.Snapshot(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.path)
}
