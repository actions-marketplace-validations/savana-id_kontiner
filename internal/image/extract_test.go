package image

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ent is one tar entry; typ defaults to a regular file.
type ent struct {
	name, body, link string
	typ              byte
	mode             int64
}

func layerTar(t *testing.T, ents ...ent) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range ents {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o644
			if h.Typeflag == tar.TypeDir {
				h.Mode = 0o755
			}
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// sandbox is a parent dir with the rootfs and an "outside" dir next to it,
// so escapes are observable.
type sandbox struct{ parent, rootfs, outside string }

func newSandbox(t *testing.T) sandbox {
	p := t.TempDir()
	s := sandbox{p, filepath.Join(p, "rootfs"), filepath.Join(p, "outside")}
	for _, d := range []string{s.rootfs, s.outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.outside, "victim"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s sandbox) apply(t *testing.T, layers ...[]byte) (*Unpacker, error) {
	t.Helper()
	u, err := NewUnpacker(s.rootfs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { u.Close() })
	for _, l := range layers {
		if err := u.Apply(bytes.NewReader(l)); err != nil {
			return u, err
		}
	}
	return u, nil
}

// outsideUntouched fails if anything outside the rootfs changed.
func (s sandbox) outsideUntouched(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.outside, "victim"))
	if err != nil || string(b) != "original" {
		t.Errorf("outside/victim changed: %q %v", b, err)
	}
	ents, _ := os.ReadDir(s.outside)
	if len(ents) != 1 {
		t.Errorf("outside has %d entries, want only victim", len(ents))
	}
	top, _ := os.ReadDir(s.parent)
	if len(top) != 2 {
		t.Errorf("parent has %d entries, want rootfs and outside", len(top))
	}
}

func (s sandbox) read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.rootfs, p))
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func (s sandbox) exists(p string) bool {
	_, err := os.Lstat(filepath.Join(s.rootfs, p))
	return err == nil
}

func TestUnpackBasic(t *testing.T) {
	s := newSandbox(t)
	_, err := s.apply(t, layerTar(t,
		ent{name: "./", typ: tar.TypeDir, mode: 0o700},
		ent{name: "bin/", typ: tar.TypeDir},
		ent{name: "bin/app", body: "#!app", mode: 0o755},
		ent{name: "etc/conf", body: "a=1"}, // parent created implicitly
		ent{name: "usr/lib/x", body: "lib"},
		ent{name: "lib", typ: tar.TypeSymlink, link: "usr/lib"},
		ent{name: "bin/hard", typ: tar.TypeLink, link: "bin/app"},
		ent{name: "lib/y", body: "via relative symlink"},
		ent{name: "etc/abs", typ: tar.TypeSymlink, link: "/usr/lib/x"},
		ent{name: "dev/null", typ: tar.TypeChar},
	))
	if err != nil {
		t.Fatal(err)
	}
	if s.read(t, "bin/app") != "#!app" || s.read(t, "etc/conf") != "a=1" || s.read(t, "usr/lib/y") != "via relative symlink" {
		t.Error("content mismatch")
	}
	if fi, _ := os.Stat(filepath.Join(s.rootfs, "bin/app")); fi.Mode().Perm() != 0o755 {
		t.Errorf("bin/app mode %v", fi.Mode())
	}
	a, _ := os.Stat(filepath.Join(s.rootfs, "bin/app"))
	h, _ := os.Stat(filepath.Join(s.rootfs, "bin/hard"))
	if !os.SameFile(a, h) {
		t.Error("hard link not linked")
	}
	if l, _ := os.Readlink(filepath.Join(s.rootfs, "etc/abs")); l != "/usr/lib/x" {
		t.Errorf("absolute symlink stored as %q", l)
	}
	if s.exists("dev/null") {
		t.Error("device node created")
	}
	if fi, _ := os.Stat(s.rootfs); fi.Mode().Perm() != 0o700 {
		t.Errorf("rootfs mode not taken from the ./ entry: %v", fi.Mode())
	}
}

func TestUnpackTraversalIsClamped(t *testing.T) {
	s := newSandbox(t)
	if _, err := s.apply(t, layerTar(t,
		ent{name: "../outside/victim", body: "pwned"},
		ent{name: "/../../outside/new", body: "pwned"},
		ent{name: "a/../../outside/x", body: "pwned"},
	)); err != nil {
		t.Fatal(err)
	}
	s.outsideUntouched(t)
	if s.read(t, "outside/victim") != "pwned" {
		t.Error("clamped entry not placed inside the rootfs")
	}
}

func TestUnpackSymlinkEscapes(t *testing.T) {
	cases := map[string][][]ent{
		"write through relative symlink dir": {{{name: "esc", typ: tar.TypeSymlink, link: "../outside"}}, {{name: "esc/victim", body: "pwned"}}},
		"write through absolute symlink dir": {{{name: "esc", typ: tar.TypeSymlink, link: "/OUTSIDE"}}, {{name: "esc/victim", body: "pwned"}}},
		"same layer":                         {{{name: "esc", typ: tar.TypeSymlink, link: "../outside"}, {name: "esc/new", body: "pwned"}}},
		"mkdir through symlink":              {{{name: "esc", typ: tar.TypeSymlink, link: "../outside"}, {name: "esc/d/", typ: tar.TypeDir}}},
		"hard link to outside via symlink":   {{{name: "esc", typ: tar.TypeSymlink, link: "../outside"}, {name: "h", typ: tar.TypeLink, link: "esc/victim"}}},
		"whiteout through symlink":           {{{name: "esc", typ: tar.TypeSymlink, link: "../outside"}}, {{name: "esc/.wh.victim"}}},
		"opaque through symlink":             {{{name: "esc", typ: tar.TypeSymlink, link: "../outside"}}, {{name: "esc/.wh..wh..opq"}}},
	}
	for name, layers := range cases {
		t.Run(name, func(t *testing.T) {
			s := newSandbox(t)
			var tars [][]byte
			for _, l := range layers {
				for i := range l {
					l[i].link = strings.ReplaceAll(l[i].link, "/OUTSIDE", s.outside)
				}
				tars = append(tars, layerTar(t, l...))
			}
			if _, err := s.apply(t, tars...); err == nil && !strings.HasPrefix(name, "opaque") && !strings.HasPrefix(name, "whiteout") {
				t.Error("escape not refused")
			}
			s.outsideUntouched(t)
		})
	}
}

// A later layer's file replaces a symlink at that path instead of writing
// through it.
func TestUnpackFileReplacesSymlink(t *testing.T) {
	s := newSandbox(t)
	if _, err := s.apply(t,
		layerTar(t, ent{name: "victim", typ: tar.TypeSymlink, link: "../outside/victim"}),
		layerTar(t, ent{name: "victim", body: "mine"}),
	); err != nil {
		t.Fatal(err)
	}
	s.outsideUntouched(t)
	if fi, _ := os.Lstat(filepath.Join(s.rootfs, "victim")); !fi.Mode().IsRegular() || s.read(t, "victim") != "mine" {
		t.Error("symlink not replaced by a regular file")
	}
}

func TestUnpackWhiteouts(t *testing.T) {
	s := newSandbox(t)
	if _, err := s.apply(t,
		layerTar(t, ent{name: "a/x", body: "x"}, ent{name: "a/y", body: "y"}, ent{name: "b/z", body: "z"}, ent{name: "c", body: "file"}),
		layerTar(t, ent{name: "a/.wh.x"}, ent{name: ".wh.b"}, ent{name: "c/", typ: tar.TypeDir}, ent{name: "c/in", body: "dir now"}),
	); err != nil {
		t.Fatal(err)
	}
	if s.exists("a/x") || s.exists("b") || !s.exists("a/y") || s.exists(".wh.b") || s.exists("a/.wh.x") {
		t.Error("whiteouts not applied")
	}
	if s.read(t, "c/in") != "dir now" {
		t.Error("directory did not replace file")
	}
}

func TestUnpackOpaque(t *testing.T) {
	s := newSandbox(t)
	if _, err := s.apply(t,
		layerTar(t, ent{name: "d/old", body: "1"}, ent{name: "d/sub/old2", body: "2"}, ent{name: "keep/k", body: "k"}),
		// Entries of this layer before and after the opaque marker survive.
		layerTar(t, ent{name: "d/sub/new2", body: "n2"}, ent{name: "d/.wh..wh..opq"}, ent{name: "d/new", body: "n"}),
	); err != nil {
		t.Fatal(err)
	}
	if s.exists("d/old") || s.exists("d/sub/old2") || s.exists("d/.wh..wh..opq") {
		t.Error("lower-layer content survived the opaque whiteout")
	}
	if s.read(t, "d/new") != "n" || s.read(t, "d/sub/new2") != "n2" || s.read(t, "keep/k") != "k" {
		t.Error("content of this layer or other dirs removed")
	}
}

func TestUnpackRejects(t *testing.T) {
	s := newSandbox(t)
	if _, err := s.apply(t, layerTar(t, ent{name: "a/x", body: "x"}), layerTar(t, ent{name: "a/.wh.."})); err == nil {
		t.Error("whiteout of .. accepted")
	}
	if !s.exists("a/x") {
		t.Error("invalid whiteout removed something")
	}
	s = newSandbox(t)
	u, err := NewUnpacker(s.rootfs)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	u.MaxBytes = 10
	if err := u.Apply(bytes.NewReader(layerTar(t, ent{name: "a", body: "123456"}, ent{name: "b", body: "123456"}))); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Errorf("size limit: %v", err)
	}
	if err := u.Apply(bytes.NewReader([]byte("not a tar at all, definitely not"))); err == nil {
		t.Error("garbage accepted")
	}
}

func TestUnpackShiftRange(t *testing.T) {
	u := &Unpacker{Shift: &IDShift{UID: 100000, GID: 200000, Size: 65536}}
	if uid, gid, err := u.hostIDs(1000, 50); err != nil || uid != 101000 || gid != 200050 {
		t.Errorf("hostIDs = %d %d %v", uid, gid, err)
	}
	for _, ids := range [][2]int{{65536, 0}, {0, 70000}, {-1, 0}} {
		if _, _, err := u.hostIDs(ids[0], ids[1]); err == nil {
			t.Errorf("%v accepted", ids)
		}
	}
	// Checked even when not running as root (no chown), so a cache never
	// holds an image the namespace cannot represent.
	s := newSandbox(t)
	u2, err := NewUnpacker(s.rootfs)
	if err != nil {
		t.Fatal(err)
	}
	defer u2.Close()
	u2.Chown, u2.Shift = false, &IDShift{UID: 100000, GID: 100000, Size: 1000}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 5000})
	tw.Close()
	if err := u2.Apply(&buf); err == nil || !strings.Contains(err.Error(), "outside the user namespace") {
		t.Errorf("out-of-range owner: %v", err)
	}
}
