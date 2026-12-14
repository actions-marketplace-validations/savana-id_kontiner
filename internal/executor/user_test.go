package executor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveUser(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "etc"), 0o755)
	os.WriteFile(filepath.Join(root, "etc/passwd"), []byte("# comment\nroot:x:0:0::/root:/bin/sh\napp:x:1000:1001::/app:/bin/sh\nbad:x:zz:1::/:/bin/sh\n"), 0o644)
	os.WriteFile(filepath.Join(root, "etc/group"), []byte("root:x:0:\nstaff:x:50:\n"), 0o644)
	cases := []struct {
		spec     string
		uid, gid uint32
		ok       bool
	}{
		{"", 0, 0, true},
		{"app", 1000, 1001, true},
		{"1000", 1000, 1001, true}, // primary group from passwd
		{"4242", 4242, 0, true},    // unknown numeric uid: group 0
		{"app:staff", 1000, 50, true},
		{"app:77", 1000, 77, true},
		{"5:6", 5, 6, true},
		{"ghost", 0, 0, false},
		{"app:ghosts", 0, 0, false},
		{"bad", 0, 0, false},
	}
	for _, c := range cases {
		uid, gid, err := resolveUser(root, c.spec)
		if (err == nil) != c.ok || (c.ok && (uid != c.uid || gid != c.gid)) {
			t.Errorf("%q = %d:%d %v, want %d:%d ok=%v", c.spec, uid, gid, err, c.uid, c.gid, c.ok)
		}
	}
}

// An image whose /etc/passwd links to the host's must not resolve names
// from the host.
func TestResolveUserIgnoresHostPasswd(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "etc"), 0o755)
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "etc/passwd")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveUser(root, "root"); err == nil {
		t.Error("resolved a name through a symlink to the host's /etc/passwd")
	}
}
