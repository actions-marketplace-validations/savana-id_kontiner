package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMasterUserRotateAndRevoke(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != 0 {
			t.Fatalf("kt %s: %d\n%s", strings.Join(args, " "), code, errb.String())
		}
		return out.String()
	}
	run("master", "init", "--data-dir", dir)
	first := filepath.Join(t.TempDir(), "alice")
	run("master", "user", "create", "alice", "--data-dir", dir, "--role", "operator", "--valid-for", "24h", "--out", first)
	if fi, err := os.Stat(filepath.Join(first, "client.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode: %v %v", fi, err)
	}
	second := filepath.Join(t.TempDir(), "alice")
	out := run("master", "user", "rotate", "alice", "--data-dir", dir, "--role", "operator", "--valid-for", "24h", "--out", second)
	if !strings.Contains(out, `revoked every certificate of "alice"`) || !strings.Contains(out, "issued operator identity") {
		t.Errorf("rotate: %s", out)
	}
	run("master", "user", "revoke", "--cert", filepath.Join(second, "client.crt"), "--data-dir", dir, "--reason", "test")
	list := run("master", "user", "revoked", "--data-dir", dir)
	if !strings.Contains(list, "alice: certificates issued before") || !strings.Contains(list, "alice: certificate ") || !strings.Contains(list, ": test") {
		t.Errorf("revoked list:\n%s", list)
	}
	var errb bytes.Buffer
	if code := Run([]string{"master", "user", "revoke", "--data-dir", dir}, &bytes.Buffer{}, &errb); code != 2 {
		t.Errorf("revoke without a target: %d", code)
	}
}
