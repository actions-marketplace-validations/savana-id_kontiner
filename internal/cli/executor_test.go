package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

func TestLoadRegistryAuth(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, registryAuthFile)
	missing, err := loadRegistryAuth(p)
	if err != nil {
		t.Fatalf("missing file: %v", err)
	}
	labReg, _ := name.NewRegistry("registry.lab.example:5000")
	if a, _ := missing.Resolve(labReg); a != authn.Anonymous {
		t.Fatal("missing file: not anonymous")
	}
	body := `{"registries": {"registry.lab.example:5000": {"username": "worker", "password": "s3cret"}}}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRegistryAuth(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("world-readable credentials accepted: %v", err)
	}
	os.Chmod(p, 0o600)
	kc, err := loadRegistryAuth(p)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := name.NewRegistry("registry.lab.example:5000")
	a, _ := kc.Resolve(reg)
	cfg, _ := a.Authorization()
	if cfg.Username != "worker" || cfg.Password != "s3cret" {
		t.Errorf("credentials = %+v", cfg)
	}
	other, _ := name.NewRegistry("other.example")
	if a, _ := kc.Resolve(other); a != authn.Anonymous {
		t.Error("credentials offered to another registry")
	}
}

func TestRegistryTransportCA(t *testing.T) {
	dir := t.TempDir()
	if tr, err := registryTransport(filepath.Join(dir, "none.pem")); err != nil || tr != nil {
		t.Errorf("no CA file: %v %v", tr, err)
	}
	bad := filepath.Join(dir, "bad.pem")
	os.WriteFile(bad, []byte("nope"), 0o644)
	if _, err := registryTransport(bad); err == nil {
		t.Error("non-PEM CA accepted")
	}
}

func TestWorkerRegistryLogin(t *testing.T) {
	dir := t.TempDir()
	run := func(stdin string, args ...string) (int, string, string) {
		var out, errb strings.Builder
		code := runRegistryLogin(args[0], append(args[1:], "--data-dir", dir), strings.NewReader(stdin), &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, _, msg := run("", "registry-login", "ghcr.io", "--username", "bot"); code != 2 || !strings.Contains(msg, "--password-stdin") {
		t.Errorf("login without --password-stdin: %d %s", code, msg)
	}
	if code, _, msg := run("tok-1\n", "registry-login", "ghcr.io", "--username", "bot", "--password-stdin"); code != 0 {
		t.Fatalf("login: %d %s", code, msg)
	}
	if code, _, msg := run("hub\n", "registry-login", "docker.io", "--username", "me", "--password-stdin"); code != 0 {
		t.Fatalf("login docker.io: %d %s", code, msg)
	}
	p := filepath.Join(dir, registryAuthFile)
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode: %v %v", fi, err)
	}
	kc, err := loadRegistryAuth(p)
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{"ghcr.io": "tok-1", "index.docker.io": "hub"} {
		reg, _ := name.NewRegistry(host)
		a, _ := kc.Resolve(reg)
		cfg, _ := a.Authorization()
		if cfg.Password != want {
			t.Errorf("%s: %+v", host, cfg)
		}
	}
	if code, out, _ := run("", "registry-list"); code != 0 || out != "ghcr.io\tbot\nindex.docker.io\tme\n" || strings.Contains(out, "tok-1") {
		t.Errorf("list: %d %q", code, out)
	}
	if code, _, _ := run("", "registry-logout", "ghcr.io"); code != 0 {
		t.Error("logout failed")
	}
	if code, _, _ := run("", "registry-logout", "ghcr.io"); code != 1 {
		t.Error("second logout succeeded")
	}
	if code, out, _ := run("", "registry-list"); code != 0 || out != "index.docker.io\tme\n" {
		t.Errorf("list after logout: %q", out)
	}
}
