//go:build !linux

package preflight

import "errors"

// fsType is only implemented on Linux; workers are Linux-only.
func fsType(string) (int64, error) {
	return 0, errors.New("filesystem type detection is only supported on Linux")
}
