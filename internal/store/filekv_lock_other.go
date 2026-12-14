//go:build !unix

package store

// tryLock is a no-op where flock is unavailable; Kontiner masters run on Linux.
func tryLock(string) (func(), error) { return func() {}, nil }
