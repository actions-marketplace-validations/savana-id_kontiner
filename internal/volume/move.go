package volume

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/store"
)

// Move errors.
var (
	// ErrNotOwner means the source node does not currently own the volume, so
	// it may not move it (another move may have already run).
	ErrNotOwner = errors.New("move: source node does not own the volume")
	// ErrVerifyMismatch means the replicated copy did not match the source
	// snapshot; the move is aborted and the source is left untouched.
	ErrVerifyMismatch = errors.New("move: replicated copy does not match source")
	// ErrOwnershipConflict means the ownership record changed under us during
	// commit (a concurrent move won); our partial destination is rolled back.
	ErrOwnershipConflict = errors.New("move: ownership changed during commit")
	// ErrDestExists means the destination already has a volume of this name.
	ErrDestExists = errors.New("move: destination already has this volume")
	// ErrAborted means an abort was requested before the commit and the move
	// was rolled back: the source is still the volume.
	ErrAborted = errors.New("move: aborted before commit")
)

// Ownership is the authoritative record of which node owns a volume. It lives
// in the control-plane KV store; the atomic ownership switch at commit is a
// compare-and-swap on this record, so exactly one node owns a volume at any
// time — and therefore at most one node may hold its single writer.
type Ownership struct {
	Owner      string `json:"owner"`
	Generation uint64 `json:"generation"`
}

func ownerKey(name string) string { return "volumeowner/" + name }

// Snapshotter makes and removes a read-only snapshot of a volume's data for
// transfer. On Btrfs this is `btrfs subvolume snapshot -r`.
type Snapshotter interface {
	Snapshot(ctx context.Context, srcPath, snapPath string) error
	DeleteSnapshot(ctx context.Context, snapPath string) error
}

// Replicator streams a snapshot to a staging path on the destination worker.
// On Btrfs this is `btrfs send | ssh | btrfs receive`.
type Replicator interface {
	Replicate(ctx context.Context, snapPath, destStaging string) error
}

// Verifier returns a content digest of a path so the source snapshot and the
// replicated copy can be compared before committing.
type Verifier interface {
	Digest(ctx context.Context, path string) (string, error)
}

// Mover performs a volume move between two workers. All host-specific work is
// behind the Snap/Repl/Ver interfaces so the state machine is testable offline;
// ownership is a CAS record in Owners.
type Mover struct {
	Snap   Snapshotter
	Repl   Replicator
	Ver    Verifier
	Owners store.KV
	// AbortRequested, when set, is checked before every step up to the
	// commit; true rolls the move back with ErrAborted. After the commit
	// an abort is no longer possible and is ignored.
	AbortRequested func() bool
	now            func() time.Time
}

// NewMover returns a Mover using the given interfaces.
func NewMover(snap Snapshotter, repl Replicator, ver Verifier, owners store.KV) *Mover {
	return &Mover{Snap: snap, Repl: repl, Ver: ver, Owners: owners, now: time.Now}
}

func (s Store) moveSnapPath(name, opID string) string {
	return filepath.Join(s.root, name, "snap-move-"+opID)
}
func (s Store) stagingPath(name, opID string) string {
	return filepath.Join(s.root, name, "staging-"+opID)
}

// Move transfers volume name from src (owned by fromNode) to dst (toNode). opID
// is the move operation's id; it scopes staging and the source writer hold so
// concurrent or retried moves do not collide.
//
// The sequence is: guard ownership, take an exclusive hold on the source writer
// for the whole move (so no instance can attach mid-move), snapshot the source
// read-only, replicate to a per-op destination staging area, verify the copy,
// then commit. Commit is a single CAS on the ownership record; everything
// before it is safely abortable, and an interrupted transfer leaves the source
// as sole owner (so the single-writer invariant holds). log receives a message
// per phase for the operation's progress record.
func (m *Mover) Move(ctx context.Context, name string, src, dst Store, fromNode, toNode, opID string, log func(string)) (Ownership, error) {
	if log == nil {
		log = func(string) {}
	}
	if opID == "" {
		return Ownership{}, errors.New("move: empty operation id")
	}

	owner, rev, err := m.loadOwner(name, src)
	if err != nil {
		return Ownership{}, err
	}
	if owner.Owner != fromNode {
		return Ownership{}, fmt.Errorf("%w: owned by %s", ErrNotOwner, owner.Owner)
	}
	if dst.Exists(name) {
		return Ownership{}, ErrDestExists
	}

	// Hold the source's single writer for the whole move, so no instance can
	// acquire a writable attachment between our checks and the commit. The
	// reservation is exclusive and atomic; a writer already held (by a running
	// instance or another move) fails here with ErrWriterHeld.
	moveHolder := "move/" + opID
	if err := src.Reserve(name, moveHolder); err != nil {
		return Ownership{}, err
	}

	srcMeta, err := src.Get(name)
	if err != nil {
		_ = src.Release(name, moveHolder)
		return Ownership{}, err
	}

	snapPath := src.moveSnapPath(name, opID)
	staging := dst.stagingPath(name, opID)
	// abort rolls back everything created before the ownership commit and frees
	// the source writer. The source volume itself is never deleted here.
	abort := func() {
		_ = m.Snap.DeleteSnapshot(ctx, snapPath)
		_ = os.RemoveAll(filepath.Join(dst.root, name))
		_ = src.Release(name, moveHolder)
	}

	aborted := func() bool {
		if m.AbortRequested != nil && m.AbortRequested() {
			log("abort requested: rolling back")
			abort()
			return true
		}
		return false
	}
	if aborted() {
		return Ownership{}, ErrAborted
	}

	log("snapshot source")
	if err := m.Snap.Snapshot(ctx, src.Path(name), snapPath); err != nil {
		abort()
		return Ownership{}, fmt.Errorf("snapshot: %w", err)
	}

	if aborted() {
		return Ownership{}, ErrAborted
	}
	log("replicate to destination")
	if err := os.MkdirAll(filepath.Join(dst.root, name), 0o700); err != nil {
		abort()
		return Ownership{}, err
	}
	if err := m.Repl.Replicate(ctx, snapPath, staging); err != nil {
		abort()
		return Ownership{}, fmt.Errorf("replicate: %w", err)
	}

	if aborted() {
		return Ownership{}, ErrAborted
	}
	log("verify")
	srcDigest, err := m.Ver.Digest(ctx, snapPath)
	if err != nil {
		abort()
		return Ownership{}, err
	}
	dstDigest, err := m.Ver.Digest(ctx, staging)
	if err != nil {
		abort()
		return Ownership{}, err
	}
	if srcDigest != dstDigest {
		abort()
		return Ownership{}, ErrVerifyMismatch
	}

	if aborted() {
		return Ownership{}, ErrAborted
	}
	log("commit")
	// Promote staging to the live destination data dir and write its metadata.
	if err := os.Rename(staging, dst.Path(name)); err != nil {
		abort()
		return Ownership{}, fmt.Errorf("promote staging: %w", err)
	}
	newGen := owner.Generation + 1
	dstMeta := Volume{Name: name, ID: srcMeta.ID, OwnerNode: toNode, Generation: newGen, CreatedAt: srcMeta.CreatedAt, PendingMove: opID}
	if err := dst.writeMeta(dstMeta); err != nil {
		abort()
		return Ownership{}, err
	}

	// Atomic ownership switch. Before this CAS the source is authoritative; a
	// crash here leaves ownership at fromNode and reconciliation discards the
	// destination. After it, the destination is authoritative.
	newOwner := Ownership{Owner: toNode, Generation: newGen}
	b, err := json.Marshal(newOwner)
	if err != nil {
		abort()
		return Ownership{}, err
	}
	if _, cerr := m.Owners.Put(ownerKey(name), b, rev); cerr != nil {
		if errors.Is(cerr, store.ErrConflict) {
			// Definite result: another move won ownership. Safe to roll back our
			// destination and release the source.
			abort()
			return Ownership{}, ErrOwnershipConflict
		}
		// Ambiguous result (timeout / network): the CAS may already have
		// applied. Read ownership back; never delete the destination on an
		// ambiguous error, because the transaction might have committed.
		if cur, _, rerr := m.loadOwnerNoBootstrap(name); rerr == nil && cur.Owner == toNode && cur.Generation == newGen {
			// It committed after all; fall through to source cleanup.
		} else {
			// Outcome unknown: leave the destination and keep the source writer
			// hold in place for the reconciler. Do not delete anything.
			return Ownership{}, fmt.Errorf("move: commit result unknown, cleanup deferred: %w", cerr)
		}
	}

	// Committed: destination owns the volume. Release the move hold, then remove
	// the source. Source removal is idempotent, so reconciliation can finish it.
	dstMeta.PendingMove = ""
	if err := dst.writeMeta(dstMeta); err != nil {
		// Committed regardless; ReconcileMoves confirms it from the record.
		log("destination confirmation deferred: " + err.Error())
	}
	log("remove source")
	_ = m.Snap.DeleteSnapshot(ctx, snapPath)
	_ = src.Release(name, moveHolder)
	if err := src.Delete(ctx, name); err != nil {
		// Ownership already moved; report but do not fail the move.
		log("source cleanup deferred: " + err.Error())
	}
	return newOwner, nil
}

// loadOwnerNoBootstrap reads the ownership record without creating one.
func (m *Mover) loadOwnerNoBootstrap(name string) (Ownership, int64, error) {
	it, err := m.Owners.Get(ownerKey(name))
	if err != nil {
		return Ownership{}, 0, err
	}
	var o Ownership
	if err := json.Unmarshal(it.Value, &o); err != nil {
		return Ownership{}, 0, err
	}
	return o, it.Revision, nil
}

// loadOwner reads the ownership record, bootstrapping it from the source
// volume's metadata the first time a volume is moved.
func (m *Mover) loadOwner(name string, src Store) (Ownership, int64, error) {
	if o, rev, err := m.loadOwnerNoBootstrap(name); err == nil {
		return o, rev, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return Ownership{}, 0, err
	}
	v, err := src.Get(name)
	if err != nil {
		return Ownership{}, 0, err
	}
	o := Ownership{Owner: v.OwnerNode, Generation: v.Generation}
	b, err := json.Marshal(o)
	if err != nil {
		return Ownership{}, 0, err
	}
	rev, err := m.Owners.Put(ownerKey(name), b, 0) // create-only
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			it, gerr := m.Owners.Get(ownerKey(name))
			if gerr != nil {
				return Ownership{}, 0, gerr
			}
			var o2 Ownership
			if err := json.Unmarshal(it.Value, &o2); err != nil {
				return Ownership{}, 0, err
			}
			return o2, it.Revision, nil
		}
		return Ownership{}, 0, err
	}
	return o, rev, nil
}

// --- Directory-backed reference implementations (non-Btrfs hosts and tests) ---

// DirSnapshotter snapshots by copying the directory tree. It provides a
// consistent-enough copy for non-Btrfs hosts and tests, without CoW.
type DirSnapshotter struct{}

// Snapshot copies srcPath to snapPath.
func (DirSnapshotter) Snapshot(_ context.Context, srcPath, snapPath string) error {
	if err := os.RemoveAll(snapPath); err != nil {
		return err
	}
	return copyTree(srcPath, snapPath)
}

// DeleteSnapshot removes the snapshot directory.
func (DirSnapshotter) DeleteSnapshot(_ context.Context, snapPath string) error {
	return os.RemoveAll(snapPath)
}

// CopyReplicator replicates by copying the snapshot tree to the staging path.
type CopyReplicator struct{}

// Replicate copies snapPath to destStaging.
func (CopyReplicator) Replicate(_ context.Context, snapPath, destStaging string) error {
	if err := os.RemoveAll(destStaging); err != nil {
		return err
	}
	return copyTree(snapPath, destStaging)
}

// TreeVerifier digests a directory tree (relative paths plus file contents) with
// SHA-256, so source and destination can be compared byte-for-byte.
type TreeVerifier struct{}

// Digest returns a hex SHA-256 over the tree at path.
func (TreeVerifier) Digest(_ context.Context, path string) (string, error) {
	h := sha256.New()
	var entries []string
	err := filepath.Walk(path, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(path, p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			entries = append(entries, "d:"+rel)
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		entries = append(entries, "f:"+rel+":"+hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(entries)
	for _, e := range entries {
		_, _ = io.WriteString(h, e)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}
