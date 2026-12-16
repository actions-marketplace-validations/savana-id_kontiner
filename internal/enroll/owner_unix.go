//go:build unix

package enroll

import (
	"os"
	"path/filepath"
	"syscall"
)

// Seams for tests, which cannot run as root.
var (
	geteuid = os.Geteuid
	chown   = os.Chown
)

// matchDirOwner gives a file root just created the owner of its directory.
// The master runs as its own user (kontiner-master) and must keep reading the
// store; an operator who issues a token with sudo would otherwise leave a
// root-owned 0600 file behind, and every later enrollment fails with 403.
// Files created by any other user are left as they are.
func matchDirOwner(f *os.File) error {
	if geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(filepath.Dir(f.Name()))
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return nil
	}
	return chown(f.Name(), int(st.Uid), int(st.Gid))
}
