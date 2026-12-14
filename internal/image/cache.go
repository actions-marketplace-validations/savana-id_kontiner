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

// EnsureDir creates the rootfs directory for a digest and returns its path so
// a fetcher can extract into it.
func (c Cache) EnsureDir(d Digest) (string, error) {
	rootfs := c.RootfsDir(d)
	if err := os.MkdirAll(rootfs, 0o700); err != nil {
		return "", err
	}
	return rootfs, nil
}

// Commit marks a digest directory as fully extracted and ready to use.
func (c Cache) Commit(d Digest) error {
	f, err := os.OpenFile(filepath.Join(c.Dir(d), readyMarker), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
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
		if !algo.IsDir() {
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
