//go:build !unix

package enroll

// lockFile is a no-op on platforms without flock; workers and the master run
// on Unix, where lock_unix.go provides the real cross-process lock.
func lockFile(string) (func(), error) {
	return func() {}, nil
}
