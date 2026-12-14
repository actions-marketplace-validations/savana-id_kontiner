//go:build linux

package preflight

import "syscall"

// fsType returns the statfs f_type for the filesystem containing path.
func fsType(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	// Type is int64 on 64-bit architectures, which is where workers run.
	return int64(st.Type), nil
}
