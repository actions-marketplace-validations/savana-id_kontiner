package volume

import (
	"context"
	"os"
	"os/exec"

	"github.com/savana-id/kontiner/internal/runtime"
)

// DirSubvolumer backs volumes with plain directories. It is used on non-Btrfs
// hosts and in tests; it provides persistence but not Btrfs snapshots.
type DirSubvolumer struct{}

// Create makes the volume directory.
func (DirSubvolumer) Create(_ context.Context, path string) error {
	return os.MkdirAll(path, 0o700)
}

// Delete removes the volume directory and its contents.
func (DirSubvolumer) Delete(_ context.Context, path string) error {
	return os.RemoveAll(path)
}

// BtrfsSubvolumer backs volumes with Btrfs subvolumes via the btrfs tool, so
// they can be snapshotted for moves and backups.
type BtrfsSubvolumer struct {
	Binary string                                                      // defaults to "btrfs"
	Run    func(ctx context.Context, name string, args []string) error // injectable for tests
}

func (b BtrfsSubvolumer) binary() string {
	if b.Binary == "" {
		return "btrfs"
	}
	return b.Binary
}

func (b BtrfsSubvolumer) run(ctx context.Context, args []string) error {
	if b.Run != nil {
		return b.Run(ctx, b.binary(), args)
	}
	cmd := exec.CommandContext(ctx, b.binary(), args...)
	cmd.Stdout = os.Stdout
	return run(cmd) // stderr goes into the error
}

// Create creates a Btrfs subvolume at path.
func (b BtrfsSubvolumer) Create(ctx context.Context, path string) error {
	return b.run(ctx, []string{"subvolume", "create", path})
}

// Delete deletes the Btrfs subvolume at path.
func (b BtrfsSubvolumer) Delete(ctx context.Context, path string) error {
	return b.run(ctx, []string{"subvolume", "delete", path})
}

// BtrfsSnapshotter makes read-only Btrfs snapshots for volume moves, reusing
// the same injectable runner as BtrfsSubvolumer.
type BtrfsSnapshotter struct {
	BtrfsSubvolumer
}

// Snapshot creates a read-only snapshot of srcPath at snapPath.
func (b BtrfsSnapshotter) Snapshot(ctx context.Context, srcPath, snapPath string) error {
	return b.run(ctx, []string{"subvolume", "snapshot", "-r", srcPath, snapPath})
}

// DeleteSnapshot deletes the snapshot subvolume at snapPath.
func (b BtrfsSnapshotter) DeleteSnapshot(ctx context.Context, snapPath string) error {
	return b.run(ctx, []string{"subvolume", "delete", snapPath})
}

// BindMount returns the OCI mount that attaches a volume's host path into a
// container at mountPath. The volume lives outside the disposable rootfs, so
// its data persists across instances.
func BindMount(hostPath, mountPath string, readOnly bool) runtime.Mount {
	opts := []string{"rbind"}
	if readOnly {
		opts = append(opts, "ro")
	} else {
		opts = append(opts, "rw")
	}
	return runtime.Mount{Destination: mountPath, Type: "bind", Source: hostPath, Options: opts}
}
