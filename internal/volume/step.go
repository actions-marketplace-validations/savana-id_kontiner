package volume

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/savana-id/kontiner/internal/store"
	"golang.org/x/sys/unix"
)

// These are the steps of a move between two workers, each of which sees only
// its own store. The master orders them (internal/master/migrate_instance.go):
//
//	source               destination
//	CheckSource          CheckDestination
//	StartSend, then a send stream to
//	                     StartReceive, and a digest of what arrived
//	                     Install: the copy can be mounted, by its generation
//	                     ConfirmMove, once the ownership record names it
//	EndSend, when the move is given up
//
// Each can be repeated: an agent that restarts is told the step again. Until
// the ownership record is switched the source is the volume, and its writer is
// held by the move. ReconcileMoves removes what is left on both sides.

// ErrNested means that a volume has another filesystem or subvolume inside,
// which a snapshot leaves out.
var ErrNested = errors.New("contains another filesystem or a nested subvolume, whose data would stay behind")

func moveHolder(op string) string { return "move/" + op }

// CheckSource reports the volume and about how much it holds, or why it
// cannot be moved. The volume can be in use.
func (s Store) CheckSource(ctx context.Context, name string) (Volume, int64, error) {
	v, err := s.Get(name)
	if err != nil {
		return v, 0, err
	}
	if v.PendingMove != "" {
		return v, 0, fmt.Errorf("volume %s is an unconfirmed copy of move %s", name, v.PendingMove)
	}
	size, err := treeSize(ctx, s.Path(name))
	return v, size, err
}

// treeSize adds up the files below root. Files may come and go meanwhile.
func treeSize(ctx context.Context, root string) (int64, error) {
	var top syscall.Stat_t
	if err := syscall.Lstat(root, &top); err != nil {
		return 0, err
	}
	var size int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var st syscall.Stat_t
		if err == nil {
			err = syscall.Lstat(p, &st)
		}
		switch {
		case errors.Is(err, fs.ErrNotExist) && p != root:
			return nil
		case err != nil:
			return err
		case d.IsDir() && st.Dev != top.Dev: // a subvolume has its own device
			return fmt.Errorf("%s: %w", p, ErrNested)
		}
		size += st.Blocks * 512
		return nil
	})
	return size, err
}

// CheckDestination reports how much is free here, or why the volume cannot
// be received.
func (s Store) CheckDestination(name string) (free int64, err error) {
	if err := ValidateName(name); err != nil {
		return 0, err
	}
	if _, err := os.Lstat(filepath.Join(s.root, name)); err == nil {
		return 0, fmt.Errorf("%w: %s", ErrDestExists, name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	var st unix.Statfs_t
	if err := unix.Statfs(s.root, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * st.Bsize, nil
}

// StartSend holds the volume's writer for move op and takes the read-only
// snapshot to send. It fails while an instance has the volume.
func (s Store) StartSend(ctx context.Context, snap Snapshotter, name, op string) (snapPath string, err error) {
	if err := s.Reserve(name, moveHolder(op)); err != nil {
		return "", err
	}
	snapPath = s.moveSnapPath(name, op)
	if _, err := os.Lstat(snapPath); err == nil { // of an earlier attempt
		if err := snap.DeleteSnapshot(ctx, snapPath); err != nil {
			return "", err
		}
	}
	if err := snap.Snapshot(ctx, s.Path(name), snapPath); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	return snapPath, nil
}

// EndSend gives the volume back: it removes the snapshot and the hold of
// move op.
func (s Store) EndSend(ctx context.Context, snap Snapshotter, name, op string) error {
	p := s.moveSnapPath(name, op)
	if _, err := os.Lstat(p); err == nil {
		if err := snap.DeleteSnapshot(ctx, p); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if holder, err := s.Writer(name); err != nil || holder != moveHolder(op) {
		return err
	}
	return s.Release(name, moveHolder(op))
}

// StartReceive makes room for the copy that move op receives, without what an
// earlier attempt left. It returns where to receive it, and the name of the
// snapshot in the stream. The receive directory is there from now on: it tells
// ReconcileMoves that the volume's directory, which has no data yet, is in use.
func (s Store) StartReceive(ctx context.Context, name, op string) (staging, base string, err error) {
	if err := ValidateName(name); err != nil {
		return "", "", err
	}
	if s.Exists(name) {
		return "", "", fmt.Errorf("%w: %s", ErrDestExists, name)
	}
	base, staging = filepath.Base(s.moveSnapPath(name, op)), s.stagingPath(name, op)
	for _, p := range []string{staging + ".recv", staging} {
		if _, err := os.Lstat(p); err == nil {
			if err := s.removeReceived(ctx, p); err != nil {
				return "", "", fmt.Errorf("remove an earlier attempt: %w", err)
			}
		}
	}
	for try := 0; ; try++ {
		err := os.MkdirAll(staging+".recv", 0o700)
		if err == nil {
			return staging, base, nil
		}
		// ReconcileMoves can remove the empty parent just before.
		if !errors.Is(err, fs.ErrNotExist) || try == 10 {
			return "", "", err
		}
	}
}

// Install turns the received copy into a volume of the given generation. It
// is not the volume yet: PendingMove says so until ConfirmMove.
func (s Store) Install(name, op, node, id string, generation uint64, like Volume) error {
	if cur, err := s.Get(name); err == nil {
		if cur.PendingMove == op && cur.Generation == generation {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrDestExists, name)
	}
	err := os.Rename(s.stagingPath(name, op), s.Path(name))
	if errors.Is(err, fs.ErrNotExist) {
		if _, serr := os.Lstat(s.Path(name)); serr == nil {
			err = nil // renamed before the agent stopped
		}
	}
	if err != nil {
		return err
	}
	if err := s.writeMeta(Volume{Name: name, ID: id, OwnerNode: node, Generation: generation, CreatedAt: like.CreatedAt, PendingMove: op}); err != nil {
		return err
	}
	return s.sync(name) // an instance writes to it next, and the source goes once that is ready
}

// sync writes what is in memory of the volume's filesystem to disk.
func (s Store) sync(name string) error {
	d, err := os.Open(filepath.Join(s.root, name))
	if err != nil {
		return err
	}
	defer d.Close()
	return unix.Syncfs(int(d.Fd()))
}

// removeReceived removes a staging copy, or the directory that a copy was
// being received in: the subvolumes in it are read-only once received.
func (s Store) removeReceived(ctx context.Context, p string) error {
	subs := []string{p}
	if strings.HasSuffix(p, ".recv") {
		ents, err := os.ReadDir(p)
		if err != nil {
			return err
		}
		subs = nil
		for _, e := range ents {
			subs = append(subs, filepath.Join(p, e.Name()))
		}
	}
	for _, sub := range subs {
		// A plain directory is not a subvolume; RemoveAll takes it.
		_ = s.sv.Delete(ctx, sub)
	}
	return os.RemoveAll(p)
}

// ConfirmMove records that the ownership record names this copy, and returns
// once the copy is on disk: the source is deleted next.
func (s Store) ConfirmMove(name string, generation uint64) error {
	v, err := s.Get(name)
	if err != nil {
		return err
	}
	if v.Generation != generation {
		return fmt.Errorf("volume %s here is generation %d, not %d", name, v.Generation, generation)
	}
	if v.PendingMove != "" {
		v.PendingMove = ""
		if err := s.writeMeta(v); err != nil {
			return err
		}
	}
	return s.sync(name)
}

// DigestVolume is over everything that a move must carry: names, types,
// modes, owners, links, extended attributes, and contents. read is told how
// many bytes were read.
func DigestVolume(ctx context.Context, root string, read func(int64)) (string, error) {
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var top unix.Statfs_t
	if err := unix.Statfs(root, &top); err != nil {
		return "", err
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		// What a snapshot shows in the place of a nested subvolume.
		if d.IsDir() && top.Type == unix.BTRFS_SUPER_MAGIC && st.Ino == 2 {
			return fmt.Errorf("%s: %w", rel, ErrNested)
		}
		field(h, []byte(rel))
		for _, n := range []uint64{uint64(st.Mode), uint64(st.Uid), uint64(st.Gid), uint64(st.Rdev)} {
			number(h, n)
		}
		if err := xattrs(h, p); err != nil {
			return err
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			to, err := os.Readlink(p)
			if err != nil {
				return err
			}
			field(h, []byte(to))
		case unix.S_IFREG:
			number(h, uint64(st.Size))
			f, err := os.OpenFile(p, os.O_RDONLY|unix.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			for {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				n, err := f.Read(buf)
				_, _ = h.Write(buf[:n])
				if read != nil {
					read(int64(n))
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func number(h hash.Hash, n uint64) { _ = binary.Write(h, binary.LittleEndian, n) }

func field(h hash.Hash, b []byte) {
	number(h, uint64(len(b)))
	_, _ = h.Write(b)
}

func xattrs(h hash.Hash, p string) error {
	names, err := xattr(func(b []byte) (int, error) { return unix.Llistxattr(p, b) })
	if errors.Is(err, unix.ENOTSUP) {
		number(h, 0)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: list attributes: %w", p, err)
	}
	var list []string
	for len(names) > 0 {
		i := slices.Index(names, 0)
		if i < 0 {
			i = len(names)
		}
		list = append(list, string(names[:i]))
		names = names[min(i+1, len(names)):]
	}
	slices.Sort(list)
	number(h, uint64(len(list)))
	for _, n := range list {
		v, err := xattr(func(b []byte) (int, error) { return unix.Lgetxattr(p, n, b) })
		if err != nil {
			return fmt.Errorf("%s: attribute %s: %w", p, n, err)
		}
		field(h, []byte(n))
		field(h, v)
	}
	return nil
}

func xattr(get func([]byte) (int, error)) ([]byte, error) {
	for {
		n, err := get(nil)
		if err != nil || n == 0 {
			return nil, err
		}
		b := make([]byte, n)
		if n, err = get(b); errors.Is(err, unix.ERANGE) {
			continue // it grew
		}
		return b[:max(n, 0)], err
	}
}

// EnsureOwnership records o for a volume that has no record yet, and refuses
// a record that says something else.
func EnsureOwnership(kv store.KV, name string, o Ownership) error {
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if _, err := kv.Put(ownerKey(name), raw, 0); err == nil || !errors.Is(err, store.ErrConflict) {
		return err
	}
	cur, _, err := LoadOwnership(kv, name)
	if err == nil && cur != o {
		err = fmt.Errorf("%w: the record of %s names %s at generation %d, not %s at %d", ErrNotOwner, name, cur.Owner, cur.Generation, o.Owner, o.Generation)
	}
	return err
}

// SwitchOwnership changes the record of name from one owner to the next, in
// one compare-and-swap. It does nothing when that is done already.
func SwitchOwnership(kv store.KV, name string, from, to Ownership) error {
	it, err := kv.Get(ownerKey(name))
	if err != nil {
		return err
	}
	var cur Ownership
	if err := json.Unmarshal(it.Value, &cur); err != nil {
		return err
	}
	switch cur {
	case to:
		return nil
	case from:
	default:
		return fmt.Errorf("%w: %s", ErrOwnershipConflict, name)
	}
	raw, err := json.Marshal(to)
	if err != nil {
		return err
	}
	_, err = kv.Put(ownerKey(name), raw, it.Revision)
	return err
}
