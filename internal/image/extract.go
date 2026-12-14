package image

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

const (
	whiteoutPrefix = ".wh."
	whiteoutOpaque = ".wh..wh..opq"
)

// DefaultMaxRootfsBytes caps the bytes of regular files an image may unpack.
const DefaultMaxRootfsBytes int64 = 20 << 30

// Unpacker applies OCI layer tars to a rootfs. Every path is resolved
// through an os.Root, so neither "../" names nor symlinks (from this or an
// earlier layer) can reach outside the rootfs.
type Unpacker struct {
	root *os.Root
	// MaxBytes caps the total regular-file bytes written (0 = default).
	MaxBytes int64
	// Chown applies the tar's uid/gid. It needs root; off, files belong to
	// the extracting user.
	Chown bool
	// Shift maps the tar's IDs into a user namespace's host range: a file of
	// container uid N is owned by host uid Shift.UID+N. Nil keeps the IDs.
	Shift *IDShift

	written int64
	// Skipped counts entries not created: device nodes and FIFOs (a
	// container gets its devices from the runtime, never from the image).
	Skipped int
}

// NewUnpacker opens rootfsDir as the root that layers are applied to.
func NewUnpacker(rootfsDir string) (*Unpacker, error) {
	root, err := os.OpenRoot(rootfsDir)
	if err != nil {
		return nil, err
	}
	return &Unpacker{root: root, Chown: os.Geteuid() == 0}, nil
}

// InitRoot gives the rootfs root the conventional 0755, owned by (mapped)
// root, before layers apply; a layer's "./" entry may override it.
func (u *Unpacker) InitRoot() error {
	if err := u.chown(".", &tar.Header{}); err != nil {
		return err
	}
	return u.root.Chmod(".", 0o755)
}

// Close releases the rootfs handle.
func (u *Unpacker) Close() error { return u.root.Close() }

// cleanName maps a tar entry name to a path relative to the rootfs root
// ("." for the root itself). Leading "/" and ".." are clamped lexically; the
// os.Root then refuses anything that would still escape through a symlink.
func cleanName(name string) string {
	p := path.Clean("/" + name)
	if p == "/" {
		return "."
	}
	return p[1:]
}

// Apply extracts one layer tar, in order on top of the earlier layers,
// honouring OCI whiteouts.
func (u *Unpacker) Apply(r io.Reader) error {
	max := u.MaxBytes
	if max <= 0 {
		max = DefaultMaxRootfsBytes
	}
	// added holds the paths this layer created, and their parents: an opaque
	// whiteout removes only what lower layers put in a directory.
	added := map[string]bool{}
	markAdded := func(p string) {
		for ; p != "." && !added[p]; p = path.Dir(p) {
			added[p] = true
		}
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read layer: %w", err)
		}
		name := cleanName(hdr.Name)
		dir, base := path.Dir(name), path.Base(name)
		switch {
		case base == whiteoutOpaque:
			if err := u.opaque(dir, added); err != nil {
				return fmt.Errorf("opaque whiteout %s: %w", dir, err)
			}
			continue
		case strings.HasPrefix(base, whiteoutPrefix):
			target := base[len(whiteoutPrefix):]
			if target == "" || target == "." || target == ".." {
				return fmt.Errorf("invalid whiteout %q", hdr.Name)
			}
			if err := u.root.RemoveAll(path.Join(dir, target)); err != nil {
				return fmt.Errorf("whiteout %s: %w", hdr.Name, err)
			}
			continue
		}
		if name == "." && hdr.Typeflag != tar.TypeDir {
			continue // only a directory entry can describe the rootfs itself
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			if hdr.Size < 0 || hdr.Size > max-u.written {
				return fmt.Errorf("image exceeds the rootfs size limit of %d bytes", max)
			}
		}
		if err := u.entry(tr, hdr, name); err != nil {
			return fmt.Errorf("extract %s: %w", hdr.Name, err)
		}
		markAdded(name)
	}
}

// entry creates one non-whiteout entry, replacing what lower layers left at
// that path (a directory over a directory is kept and merged).
func (u *Unpacker) entry(tr *tar.Reader, hdr *tar.Header, name string) error {
	switch hdr.Typeflag {
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		u.Skipped++
		return nil
	case tar.TypeDir, tar.TypeReg, tar.TypeRegA, tar.TypeSymlink, tar.TypeLink:
	default:
		return nil // pax/GNU metadata entries already consumed by archive/tar
	}
	mode := hdr.FileInfo().Mode()
	if name == "." { // the rootfs root: take the entry's owner and mode
		if err := u.chown(name, hdr); err != nil {
			return err
		}
		return u.root.Chmod(name, mode&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky))
	}
	if err := u.root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	if fi, err := u.root.Lstat(name); err == nil {
		if !(fi.IsDir() && hdr.Typeflag == tar.TypeDir) {
			if err := u.root.RemoveAll(name); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := u.root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	case tar.TypeReg, tar.TypeRegA:
		// O_EXCL: never write through a link left at this path.
		f, err := u.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, io.LimitReader(tr, hdr.Size))
		u.written += n
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		if n != hdr.Size {
			return io.ErrUnexpectedEOF
		}
	case tar.TypeSymlink:
		// The target is stored as is; it is resolved inside the container.
		if err := u.root.Symlink(hdr.Linkname, name); err != nil {
			return err
		}
		return u.chown(name, hdr)
	case tar.TypeLink:
		if err := u.root.Link(cleanName(hdr.Linkname), name); err != nil {
			return err
		}
		return nil // shares mode and owner with its target
	}
	if err := u.chown(name, hdr); err != nil {
		return err
	}
	// After chown, which clears set-id bits.
	return u.root.Chmod(name, mode&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky))
}

// IDShift is the host side of a user namespace mapping (container IDs
// 0..Size-1).
type IDShift struct {
	UID, GID, Size uint32
}

// hostIDs maps a tar's uid/gid to host IDs, refusing IDs the namespace
// cannot represent.
func (u *Unpacker) hostIDs(uid, gid int) (int, int, error) {
	if uid < 0 || gid < 0 {
		return 0, 0, fmt.Errorf("negative owner %d:%d", uid, gid)
	}
	if u.Shift == nil {
		return uid, gid, nil
	}
	if uint64(uid) >= uint64(u.Shift.Size) || uint64(gid) >= uint64(u.Shift.Size) {
		return 0, 0, fmt.Errorf("owner %d:%d is outside the user namespace range of %d IDs", uid, gid, u.Shift.Size)
	}
	return int(u.Shift.UID) + uid, int(u.Shift.GID) + gid, nil
}

func (u *Unpacker) chown(name string, hdr *tar.Header) error {
	uid, gid, err := u.hostIDs(hdr.Uid, hdr.Gid)
	if err != nil {
		return err
	}
	if !u.Chown {
		return nil
	}
	return u.root.Lchown(name, uid, gid)
}

// opaque empties dir of everything lower layers put there, keeping what
// this layer added.
func (u *Unpacker) opaque(dir string, added map[string]bool) error {
	fi, err := u.root.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return nil
	}
	f, err := u.root.Open(dir)
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return err
	}
	for _, n := range names {
		p := path.Join(dir, n)
		if !added[p] {
			if err := u.root.RemoveAll(p); err != nil {
				return err
			}
			continue
		}
		if cfi, err := u.root.Lstat(p); err == nil && cfi.IsDir() {
			if err := u.opaque(p, added); err != nil {
				return err
			}
		}
	}
	return nil
}
