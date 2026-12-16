//go:build !unix

package enroll

import "os"

// matchDirOwner is a no-op where file ownership is not POSIX.
func matchDirOwner(*os.File) error { return nil }
