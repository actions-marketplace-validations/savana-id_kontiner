package worker

import (
	"os"
	"path/filepath"
)

// Layout describes the on-disk directory layout under a worker's data dir.
type Layout struct {
	Root      string // data dir root
	Images    string // cached rootfs per image digest
	Volumes   string // named Btrfs subvolumes
	Instances string // per-instance runtime state
}

// NewLayout derives the directory layout under root.
func NewLayout(root string) Layout {
	return Layout{
		Root:      root,
		Images:    filepath.Join(root, "images"),
		Volumes:   filepath.Join(root, "volumes"),
		Instances: filepath.Join(root, "instances"),
	}
}

// Ensure creates the directory layout if it does not already exist.
func (l Layout) Ensure() error {
	for _, dir := range []string{l.Root, l.Images, l.Volumes, l.Instances} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}
