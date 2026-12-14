package logbuf

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ErrQuotaExceeded means that, even after removing the logs of every inactive
// instance, the active instances' logs still exceed the node quota. The agent
// should surface this; the active logs are left in place.
var ErrQuotaExceeded = errors.New("logbuf: active instance logs exceed quota")

type instanceDir struct {
	path   string
	size   int64
	mtime  time.Time
	active bool
}

// EnforceQuota bounds the total size of per-instance logs under baseDir (one
// subdirectory per instance id). It removes the logs of inactive instances
// (those not in active), oldest first, until the total is within maxTotalBytes.
// Logs of active instances are never deleted; if they alone exceed the quota it
// returns ErrQuotaExceeded.
func EnforceQuota(baseDir string, active map[string]bool, maxTotalBytes int64) error {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var dirs []instanceDir
	var total int64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(baseDir, e.Name())
		sz, mt, err := dirSizeAndMtime(p)
		if err != nil {
			return err
		}
		dirs = append(dirs, instanceDir{path: p, size: sz, mtime: mt, active: active[e.Name()]})
		total += sz
	}
	if total <= maxTotalBytes {
		return nil
	}

	// Remove inactive instance logs, oldest first, until under quota.
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mtime.Before(dirs[j].mtime) })
	for _, d := range dirs {
		if total <= maxTotalBytes {
			break
		}
		if d.active {
			continue
		}
		if err := os.RemoveAll(d.path); err != nil {
			return err
		}
		total -= d.size
	}
	if total > maxTotalBytes {
		return ErrQuotaExceeded
	}
	return nil
}

func dirSizeAndMtime(dir string) (int64, time.Time, error) {
	var size int64
	var newest time.Time
	err := filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		size += info.Size()
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return size, newest, err
}
