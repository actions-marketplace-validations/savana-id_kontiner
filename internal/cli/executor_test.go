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
	if kc, err := loadRegistryAuth(p); err != nil || kc != nil {
		t.Fatalf("missing file: %v %v", kc, err)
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
