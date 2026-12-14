package image

import (
	"os"
	"path/filepath"
	"sort"
)

// readyMarker is written into a digest directory once its rootfs is fully
// extracted, so a partial or interrupted pull is never treated as present.
const readyMarker = ".ready"

// Cache is a content-addressed store of image rootfs keyed by digest, rooted
// at a worker's images directory. Each digest maps to one directory holding
// an extracted rootfs.
type Cache struct {
	root string
}

// NewCache returns a cache rooted at the given images directory.
func NewCache(root string) Cache { return Cache{root: root} }

// Dir returns the cache entry directory for a digest, holding the rootfs
// subdirectory and the ready marker.
func (c Cache) Dir(d Digest) string {
	return filepath.Join(c.root, d.Algorithm, d.Hex)
}

// RootfsDir returns the directory holding the extracted rootfs for a digest.
func (c Cache) RootfsDir(d Digest) string {
	return filepath.Join(c.Dir(d), "rootfs")
}

// Has reports whether a fully committed rootfs exists for the digest.
func (c Cache) Has(d Digest) bool {
	_, err := os.Stat(filepath.Join(c.Dir(d), readyMarker))
	return err == nil
}

// stagingDir holds in-progress pulls, one private directory each, inside
// the cache root so a finished one moves into place with a rename.
const stagingDir = ".staging"

// Staging is one pull's private directory. Extract into RootfsDir, save the
// config, then Commit; on failure Discard. Concurrent pulls of the same
// digest never share files, and a failing one removes only its own.
type Staging struct {
	c   Cache
	dir string
}

// Stage creates a private staging directory.
func (c Cache) Stage() (*Staging, error) {
	base := filepath.Join(c.root, stagingDir)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(base, "pull-")
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(filepath.Join(dir, "rootfs"), 0o700); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &Staging{c: c, dir: dir}, nil
}

// RootfsDir is where the fetcher extracts the image.
func (s *Staging) RootfsDir() string { return filepath.Join(s.dir, "rootfs") }

// SaveConfig stores the image config with the staged rootfs.
func (s *Staging) SaveConfig(cfg Config) error { return writeConfig(s.dir, cfg) }

// Discard removes the staging directory.
func (s *Staging) Discard() { _ = os.RemoveAll(s.dir) }

// Commit marks the staged image complete and moves it to its digest's
// place in one rename, so readers see either nothing or a complete entry.
// If another pull committed the digest first, this copy is discarded and
// that one is kept. The staging directory is gone afterwards either way.
func (s *Staging) Commit(d Digest) error {
	defer s.Discard()
	f, err := os.OpenFile(filepath.Join(s.dir, readyMarker), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	dest := s.c.Dir(d)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		err := os.Rename(s.dir, dest)
		if err == nil {
			return nil
		}
		if s.c.Has(d) {
			return nil // committed by a concurrent pull
		}
		if _, serr := os.Stat(dest); serr != nil || attempt > 0 {
			return err
		}
		// An incomplete entry from an older agent or a crash: entries are
		// only ever created by rename, so it is not in use. Replace it.
		if rerr := os.RemoveAll(dest); rerr != nil {
			return rerr
		}
	}
}

// Remove deletes a cached rootfs. Removing an absent digest is not an error.
func (c Cache) Remove(d Digest) error {
	err := os.RemoveAll(c.Dir(d))
	if err != nil {
		return err
	}
	// Prune the now-empty algorithm directory, ignoring "not empty".
	_ = os.Remove(filepath.Join(c.root, d.Algorithm))
	return nil
}

// List returns the digests of all committed rootfs, sorted.
func (c Cache) List() ([]Digest, error) {
	algos, err := os.ReadDir(c.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Digest
	for _, algo := range algos {
		if !algo.IsDir() || algo.Name() == stagingDir {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(c.root, algo.Name()))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			d := Digest{Algorithm: algo.Name(), Hex: e.Name()}
			if c.Has(d) {
				out = append(out, d)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}
