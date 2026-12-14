package image

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestCopySnapshotterKeepsModesAndLinks(t *testing.T) {
	src, dest := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "dest")
	mk := func(p string, mode fs.FileMode) {
		if err := os.MkdirAll(filepath.Join(src, p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(src, p), mode); err != nil {
			t.Fatal(err)
		}
	}
	os.MkdirAll(src, 0o755)
	mk("tmp", 0o1777|fs.ModeSticky)
	os.WriteFile(filepath.Join(src, "suid"), []byte("x"), 0o755)
	os.Chmod(filepath.Join(src, "suid"), 0o755|fs.ModeSetuid)
	os.WriteFile(filepath.Join(src, "a"), []byte("shared"), 0o644)
	os.Link(filepath.Join(src, "a"), filepath.Join(src, "b"))
	os.Symlink("a", filepath.Join(src, "ln"))
	mk("ro", 0o755)
	os.WriteFile(filepath.Join(src, "ro", "f"), []byte("in read-only dir"), 0o444)
	os.Chmod(filepath.Join(src, "ro"), 0o555)
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "ro"), 0o755); os.Chmod(filepath.Join(dest, "ro"), 0o755) })

	old := syscallUmask(0o077) // a strict umask must not change copied modes
	defer syscallUmask(old)
	if err := (CopySnapshotter{}).Create(context.Background(), src, dest); err != nil {
		t.Fatal(err)
	}
	check := func(p string, want fs.FileMode) {
		fi, err := os.Lstat(filepath.Join(dest, p))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSticky); got != want {
			t.Errorf("%s mode = %v, want %v", p, got, want)
		}
	}
	check("tmp", 0o777|fs.ModeSticky)
	check("suid", 0o755|fs.ModeSetuid)
	check("ro", 0o555)
	a, _ := os.Stat(filepath.Join(dest, "a"))
	b, _ := os.Stat(filepath.Join(dest, "b"))
	if !os.SameFile(a, b) {
		t.Error("hard link copied as two files")
	}
	if l, _ := os.Readlink(filepath.Join(dest, "ln")); l != "a" {
		t.Errorf("symlink = %q", l)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "ro", "f")); string(b) != "in read-only dir" {
		t.Error("read-only dir not filled")
	}
}
