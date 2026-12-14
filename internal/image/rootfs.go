package image

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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

func copyTree(src, dest string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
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
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			return copyFile(path, target, info.Mode().Perm())
		}
	})
}

func copyFile(src, dest string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
