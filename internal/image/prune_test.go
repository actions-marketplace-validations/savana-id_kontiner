package image

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, c Cache, hex string, size int) Digest {
	t.Helper()
	d := Digest{Algorithm: "sha256", Hex: strings.Repeat(hex, 64)}
	st, err := c.Stage()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(st.RootfsDir(), "blob"), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.Commit(d); err != nil {
		t.Fatal(err)
	}
	return d
}

// staged leaves a pull in staging (in progress, or interrupted) and returns
// its directory.
func staged(t *testing.T, c Cache, size int) string {
	t.Helper()
	st, err := c.Stage()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(st.RootfsDir(), "blob"), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	return st.dir
}

func TestPruneKeepsReferencedAndFreshPartials(t *testing.T) {
	c := NewCache(t.TempDir())
	used := put(t, c, "a", 100)
	unused := put(t, c, "b", 1000)
	stale := staged(t, c, 500) // interrupted pull
	fresh := staged(t, c, 50)  // pull in progress
	// An incomplete digest entry from an older agent.
	legacy := Digest{Algorithm: "sha256", Hex: strings.Repeat("c", 64)}
	os.MkdirAll(c.RootfsDir(legacy), 0o700)
	os.WriteFile(filepath.Join(c.RootfsDir(legacy), "blob"), make([]byte, 200), 0o600)

	now := time.Now()
	old := now.Add(-2 * time.Hour)
	for _, p := range []string{stale, c.Dir(legacy)} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	res, err := c.Prune(map[Digest]bool{used: true}, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Has(used) {
		t.Error("referenced image removed")
	}
	if c.Has(unused) || len(res.Removed) != 1 || res.Removed[0] != unused {
		t.Errorf("unreferenced image not removed: %+v", res)
	}
	for _, p := range []string{stale, c.Dir(legacy)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale partial %s kept", p)
		}
	}
	if len(res.Partial) != 2 {
		t.Errorf("partials = %v", res.Partial)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("in-progress pull removed: %v", err)
	}
	if res.FreedBytes != 1700 {
		t.Errorf("freed = %d, want 1700", res.FreedBytes)
	}
}

func TestPruneEmptyCache(t *testing.T) {
	res, err := NewCache(filepath.Join(t.TempDir(), "none")).Prune(nil, time.Hour, time.Now())
	if err != nil || len(res.Removed)+len(res.Partial) != 0 {
		t.Errorf("%+v %v", res, err)
	}
}
