package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
)

const snapshotVersion = 1

var (
	// ErrSnapshotVersion means the snapshot was written by an incompatible
	// version and must not be restored.
	ErrSnapshotVersion = errors.New("store: unsupported snapshot version")
	// ErrSnapshotCorrupt means the snapshot's checksum did not match its body.
	ErrSnapshotCorrupt = errors.New("store: snapshot checksum mismatch")
)

// snapshot is the serialized form of a MemKV. Checksum is a hex SHA-256 over
// the canonical JSON of body (everything but the checksum), so a corrupt or
// truncated backup is rejected before it is restored.
type snapshot struct {
	Version  int          `json:"version"`
	Checksum string       `json:"checksum"`
	Body     snapshotBody `json:"body"`
}

type snapshotBody struct {
	Epoch int64           `json:"epoch"`
	Rev   int64           `json:"rev"`
	Items map[string]Item `json:"items"`
}

func (b snapshotBody) checksum() (string, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Epoch returns the control-plane epoch. It is bumped on every Restore so that
// leases, CAS tokens, and assignments issued before the restore (which carry an
// older epoch) can be rejected — preventing stale pre-restore revisions from
// being treated as valid again.
func (m *MemKV) Epoch() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epoch
}

// Snapshot writes a consistent, checksummed point-in-time dump of the store to
// w. For the embedded single-node control plane this is the backup mechanism;
// an etcd-backed store uses etcd's own snapshot instead. The dump is taken under
// the lock, so it is consistent with concurrent writers.
func (m *MemKV) Snapshot(w io.Writer) error {
	m.mu.Lock()
	body := snapshotBody{Epoch: m.epoch, Rev: m.rev, Items: make(map[string]Item, len(m.items))}
	for k, it := range m.items {
		body.Items[k] = Item{Value: append([]byte(nil), it.Value...), Revision: it.Revision}
	}
	m.mu.Unlock()

	sum, err := body.checksum()
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(snapshot{Version: snapshotVersion, Checksum: sum, Body: body})
}

// Restore replaces the store's contents with a snapshot read from r. It is an
// offline operation: validate the format and checksum, then load. The
// control-plane epoch is advanced past the snapshot's, so any pre-restore lease,
// CAS, or assignment carrying the old epoch is no longer valid. Revisions are
// restored as-is for internal consistency; external callers must gate on Epoch.
func (m *MemKV) Restore(r io.Reader) error {
	return m.load(r, 1)
}

// load reads a verified snapshot and advances the epoch by bump: 1 for a
// disaster-recovery Restore, 0 when a FileKV reloads its own state on start.
func (m *MemKV) load(r io.Reader, bump int64) error {
	var snap snapshot
	if err := json.NewDecoder(r).Decode(&snap); err != nil {
		return err
	}
	if snap.Version != snapshotVersion {
		return ErrSnapshotVersion
	}
	sum, err := snap.Body.checksum()
	if err != nil {
		return err
	}
	if sum != snap.Checksum {
		return ErrSnapshotCorrupt
	}

	items := make(map[string]Item, len(snap.Body.Items))
	for k, it := range snap.Body.Items {
		items[k] = Item{Value: append([]byte(nil), it.Value...), Revision: it.Revision}
	}
	m.mu.Lock()
	m.rev = snap.Body.Rev
	m.epoch = snap.Body.Epoch + bump
	m.items = items
	m.mu.Unlock()
	return nil
}
