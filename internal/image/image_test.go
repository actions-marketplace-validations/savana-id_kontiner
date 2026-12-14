package image

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseDigest(t *testing.T) {
	good := "sha256:" + repeat("a", 64)
	d, err := ParseDigest(good)
	if err != nil {
		t.Fatalf("ParseDigest(%q): %v", good, err)
	}
	if d.Algorithm != "sha256" || d.String() != good {
		t.Errorf("unexpected digest %+v", d)
	}

	bad := []string{
		"",
		"sha256",
		"sha256:",
		"md5:" + repeat("a", 32),
		"sha256:" + repeat("a", 63),
		"sha256:" + repeat("A", 64), // uppercase
		"sha256:" + repeat("g", 64), // non-hex
	}
	for _, s := range bad {
		if _, err := ParseDigest(s); err == nil {
			t.Errorf("ParseDigest(%q) = nil error, want error", s)
		}
	}
}

func TestParseReference(t *testing.T) {
	dig := "sha256:" + repeat("b", 64)
	cases := []struct {
		in     string
		domain string
		repo   string
		tag    string
		hasDig bool
	}{
		{"notes", "", "notes", "latest", false},
		{"notes:1.0", "", "notes", "1.0", false},
		{"team/notes:1.0", "", "team/notes", "1.0", false},
		{"registry.lab.example/notes:1.0", "registry.lab.example", "notes", "1.0", false},
		{"registry.lab.example:5000/team/notes:1.0", "registry.lab.example:5000", "team/notes", "1.0", false},
		{"localhost/notes", "localhost", "notes", "latest", false},
		{"notes@" + dig, "", "notes", "", true},
		{"registry.lab.example/notes:1.0@" + dig, "registry.lab.example", "notes", "1.0", true},
	}
	for _, c := range cases {
		r, err := ParseReference(c.in)
		if err != nil {
			t.Errorf("ParseReference(%q): %v", c.in, err)
			continue
		}
		if r.Domain != c.domain || r.Repository != c.repo || r.Tag != c.tag || r.Digest.IsZero() == c.hasDig {
			t.Errorf("ParseReference(%q) = %+v; want domain=%q repo=%q tag=%q hasDigest=%v",
				c.in, r, c.domain, c.repo, c.tag, c.hasDig)
		}
	}

	if _, err := ParseReference(""); err == nil {
		t.Error("empty reference should error")
	}
	if _, err := ParseReference("notes@sha256:short"); err == nil {
		t.Error("bad digest in reference should error")
	}
}

func TestReferenceString(t *testing.T) {
	in := "registry.lab.example/team/notes:1.0"
	r, err := ParseReference(in)
	if err != nil {
		t.Fatal(err)
	}
	if r.String() != in {
		t.Errorf("round trip = %q, want %q", r.String(), in)
	}
}

func TestCacheLifecycle(t *testing.T) {
	c := NewCache(t.TempDir())
	d, err := ParseDigest("sha256:" + repeat("c", 64))
	if err != nil {
		t.Fatal(err)
	}

	if c.Has(d) {
		t.Fatal("empty cache should not have the digest")
	}

	st, err := c.Stage()
	if err != nil {
		t.Fatal(err)
	}
	// Extracted but not yet committed: still not "present".
	if err := os.WriteFile(filepath.Join(st.RootfsDir(), "etc-hostname"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c.Has(d) {
		t.Error("uncommitted rootfs should not count as present")
	}
	if ds, _ := c.List(); len(ds) != 0 {
		t.Errorf("staged image listed: %v", ds)
	}

	if err := st.Commit(d); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(c.RootfsDir(d), "etc-hostname")); err != nil || string(b) != "x" {
		t.Errorf("committed rootfs content: %q %v", b, err)
	}
	if _, err := os.Stat(st.dir); !os.IsNotExist(err) {
		t.Error("staging directory left after commit")
	}
	if !c.Has(d) {
		t.Error("committed rootfs should be present")
	}

	list, err := c.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].String() != d.String() {
		t.Errorf("List() = %v, want [%s]", list, d)
	}

	if err := c.Remove(d); err != nil {
		t.Fatal(err)
	}
	if c.Has(d) {
		t.Error("removed digest should be absent")
	}
}

func repeat(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}
