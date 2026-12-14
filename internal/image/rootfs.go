package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Snapshotter creates and destroys disposable rootfs derived from a cached,
// read-only image rootfs.
type Snapshotter interface {
	Create(ctx context.Context, src, dest string) error
	Destroy(ctx context.Context, dest string) error
}

// CopySnapshotter makes a disposable rootfs by copying the cached rootfs. It
// works on any filesystem; a Btrfs snapshotter replaces it on workers for
// cheap copy-on-write snapshots.
type CopySnapshotter struct{}

// Create copies the rootfs tree from src to dest.
func (CopySnapshotter) Create(_ context.Context, src, dest string) error {
	return copyTree(src, dest)
}

// Destroy removes a disposable rootfs.
func (CopySnapshotter) Destroy(_ context.Context, dest string) error {
	return os.RemoveAll(dest)
}

// RootFS prepares and discards disposable instance rootfs from cached images.
type RootFS struct {
	Cache       Cache
	Snapshotter Snapshotter
}

// Prepare creates a disposable rootfs for an instance at dest from the cached
// image. The image must already be cached (see Puller.Ensure).
func (r RootFS) Prepare(ctx context.Context, dig Digest, dest string) error {
	if !r.Cache.Has(dig) {
		return fmt.Errorf("image %s is not cached", dig)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	return r.Snapshotter.Create(ctx, r.Cache.RootfsDir(dig), dest)
}

// Discard removes a disposable rootfs created by Prepare.
func (r RootFS) Discard(ctx context.Context, dest string) error {
	return r.Snapshotter.Destroy(ctx, dest)
}

// copyTree copies a rootfs: contents, modes (with set-id and sticky bits,
// not subject to the umask), owners when running as root, symlinks as is,
// and hard links as hard links. Directory modes are applied last, so a
// read-only directory can still be filled.
func copyTree(src, dest string) error {
	chown := os.Geteuid() == 0
	type dirMode struct {
		path string
		mode os.FileMode
	}
	var dirs []dirMode
	links := map[[2]uint64]string{} // (dev, inode) -> first copy
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		st, _ := info.Sys().(*syscall.Stat_t)
		mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		switch {
		case d.IsDir():
			if err := os.Mkdir(target, 0o700); err != nil && !(rel == "." && errors.Is(err, fs.ErrExist)) {
				return err
			}
			dirs = append(dirs, dirMode{target, mode})
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if st != nil && st.Nlink > 1 {
				key := [2]uint64{uint64(st.Dev), st.Ino}
				if first, ok := links[key]; ok {
					return os.Link(first, target)
				}
				links[key] = target
			}
			if err := copyFile(path, target); err != nil {
				return err
			}
		default:
			return nil // no devices, FIFOs, or sockets in a rootfs copy
		}
		if chown && st != nil {
			if err := os.Lchown(target, int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
		}
		if info.Mode().IsRegular() {
			return os.Chmod(target, mode) // after chown, which clears set-id bits
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i].path, dirs[i].mode); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
