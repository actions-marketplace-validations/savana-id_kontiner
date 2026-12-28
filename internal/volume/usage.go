package volume

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/savana-id/kontiner/internal/cluster"
)

// Btrfs knows what a volume uses, and any limit, only while an administrator
// has turned quotas on for the filesystem (btrfs quota enable): Kontiner does
// not, as quotas slow snapshots down. The kernel shows them in
// /sys/fs/btrfs/FSID/qgroups, up to the last commit, about 30 seconds ago.

const (
	btrfsSuperMagic = 0x9123683E
	// subvolumeInode is the inode number of the top directory of every
	// subvolume (BTRFS_FIRST_FREE_OBJECTID).
	subvolumeInode  = 256
	iocInoLookup    = 0xd0009412 // BTRFS_IOC_INO_LOOKUP
	iocFsInfo       = 0x8400941f // BTRFS_IOC_FS_INFO
	limitReferenced = 1          // BTRFS_QGROUP_LIMIT_MAX_RFER
)

// ErrNoUsage means that nothing measures a volume: it is a plain directory,
// or quotas are off or being counted again.
var ErrNoUsage = errors.New("volume: usage is not measured")

// Usage returns what the volume uses, and its own limit.
func (s Store) Usage(name string) (cluster.VolumeUsage, error) {
	fsid, id, err := subvolume(s.Path(name))
	if err != nil {
		return cluster.VolumeUsage{}, err
	}
	return readQgroup(filepath.Join("/sys/fs/btrfs", fsid, "qgroups"), id)
}

// subvolume returns the filesystem's ID and the ID of the subvolume whose
// top directory is path.
func subvolume(path string) (fsid string, id uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(f.Fd()), &fs); err != nil {
		return "", 0, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return "", 0, err
	}
	// For a plain directory the kernel would name the subvolume around it.
	if fs.Type != btrfsSuperMagic || st.Ino != subvolumeInode {
		return "", 0, ErrNoUsage
	}
	// struct btrfs_ioctl_ino_lookup_args: treeid 0 asks for the subvolume of f.
	lookup := struct {
		treeID, objectID uint64
		name             [4080]byte
	}{objectID: subvolumeInode}
	if err := ioctl(f, iocInoLookup, unsafe.Pointer(&lookup)); err != nil {
		return "", 0, fmt.Errorf("volume: subvolume ID of %s: %w", path, err)
	}
	// struct btrfs_ioctl_fs_info_args
	var info struct {
		maxID, numDevices uint64
		fsid              [16]byte
		rest              [992]byte
	}
	if err := ioctl(f, iocFsInfo, unsafe.Pointer(&info)); err != nil {
		return "", 0, fmt.Errorf("volume: filesystem ID of %s: %w", path, err)
	}
	u := info.fsid
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[:4], u[4:6], u[6:8], u[8:10], u[10:]), lookup.treeID, nil
}

func ioctl(f *os.File, request uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), request, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

// readQgroup reads the quota group of one subvolume from the qgroups
// directory of its filesystem.
func readQgroup(dir string, id uint64) (cluster.VolumeUsage, error) {
	var u cluster.VolumeUsage
	// Set while the kernel counts everything again, and after it lost count.
	switch v, err := readNumber(filepath.Join(dir, "inconsistent")); {
	case err != nil && !errors.Is(err, os.ErrNotExist): // older kernels do not say
		return u, err
	case v != 0:
		return u, ErrNoUsage
	}
	group := filepath.Join(dir, fmt.Sprintf("0_%d", id))
	used, err := readNumber(filepath.Join(group, "referenced"))
	if errors.Is(err, os.ErrNotExist) { // quotas are off
		return u, ErrNoUsage
	}
	if err != nil {
		return u, err
	}
	flags, err := readNumber(filepath.Join(group, "limit_flags"))
	if err != nil {
		return u, err
	}
	u.UsedBytes = &used
	if flags&limitReferenced == 0 {
		u.Unlimited = true
		return u, nil
	}
	limit, err := readNumber(filepath.Join(group, "max_referenced"))
	if err != nil {
		return cluster.VolumeUsage{}, err
	}
	u.LimitBytes = &limit
	return u, nil
}

func readNumber(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 0, 64)
}
