package image

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// PruneResult reports what Prune removed.
type PruneResult struct {
	Removed    []Digest // committed images no instance references
	Partial    []string // abandoned partial extractions (directories)
	FreedBytes int64
}

// Prune frees disk under pressure (DESIGN.md: clean unreferenced cache). It
// removes committed images whose digest is not in referenced, and partial
// extractions older than partialGrace: staging directories of interrupted
// pulls, and digest entries without a ready marker left by older agents. A
// staging directory younger than the grace may be a pull in progress and is
// kept. Referenced images are never removed.
func (c Cache) Prune(referenced map[Digest]bool, partialGrace time.Duration, now time.Time) (PruneResult, error) {
	var res PruneResult
	algos, err := os.ReadDir(c.root)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, err
	}
	var errs []error
	for _, algo := range algos {
		if !algo.IsDir() {
			continue
		}
		if algo.Name() == stagingDir {
			// Pulls in progress, or abandoned by a crash once past the grace.
			errs = append(errs, c.pruneStaging(partialGrace, now, &res))
			continue
		}
		entries, err := os.ReadDir(filepath.Join(c.root, algo.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			d := Digest{Algorithm: algo.Name(), Hex: e.Name()}
			dir := c.Dir(d)
			if referenced[d] {
				continue
			}
			if c.Has(d) {
				size := dirSize(dir)
				if err := c.Remove(d); err != nil {
					errs = append(errs, err)
					continue
				}
				res.Removed = append(res.Removed, d)
				res.FreedBytes += size
				continue
			}
			info, err := e.Info()
			if err != nil || now.Sub(info.ModTime()) < partialGrace {
				continue
			}
			size := dirSize(dir)
			if err := os.RemoveAll(dir); err != nil {
				errs = append(errs, err)
				continue
			}
			res.Partial = append(res.Partial, dir)
			res.FreedBytes += size
		}
		_ = os.Remove(filepath.Join(c.root, algo.Name())) // only if now empty
	}
	return res, errors.Join(errs...)
}

func (c Cache) pruneStaging(grace time.Duration, now time.Time, res *PruneResult) error {
	base := filepath.Join(c.root, stagingDir)
	entries, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < grace {
			continue
		}
		dir := filepath.Join(base, e.Name())
		size := dirSize(dir)
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
			continue
		}
		res.Partial = append(res.Partial, dir)
		res.FreedBytes += size
	}
	return errors.Join(errs...)
}

func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
