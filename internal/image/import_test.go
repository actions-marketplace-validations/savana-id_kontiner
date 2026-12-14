package image

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// An image imported from an OCI layout is cached under the digest the
// registry serves, so a workload pinned to it starts with no registry.
func TestImportOCILayoutMatchesRegistryDigest(t *testing.T) {
	r := newTestRegistry(t, nil)
	web := r.image("linux", "amd64", layerTar(t, ent{name: "bin/app", body: "v1", mode: 0o755}))
	other := r.image("linux", "arm64", layerTar(t, ent{name: "bin/app", body: "arm"}))
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: web, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: other, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}})
	served := r.push("infra/registry:2", web)

	// As `skopeo copy docker://… oci:DIR` writes it: index.json -> the image's index.
	dir := filepath.Join(t.TempDir(), "oci")
	lp, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := lp.AppendIndex(idx); err != nil {
		t.Fatal(err)
	}
	cache := NewCache(t.TempDir())
	dig, err := Importer{Cache: cache}.Import(dir, amd64)
	if err != nil {
		t.Fatal(err)
	}
	if dig != served {
		t.Errorf("imported %s, registry serves %s", dig, served)
	}
	if b, _ := os.ReadFile(filepath.Join(cache.RootfsDir(dig), "bin/app")); string(b) != "v1" {
		t.Errorf("rootfs bin/app = %q", b)
	}
	if cfg, err := cache.Config(dig); err != nil || cfg.Entrypoint[0] != "/bin/app" {
		t.Errorf("config = %+v, %v", cfg, err)
	}
	// Pinned by digest, the puller uses the cache and never calls the
	// (unreachable) registry.
	ref, _ := ParseReference("registry.invalid.example/infra/registry@" + dig.String())
	p := Puller{Resolver: Registry{}, Fetcher: Registry{}, Cache: cache}
	if got, err := p.Ensure(context.Background(), ref, amd64); err != nil || got != dig {
		t.Errorf("Ensure from cache = %s, %v", got, err)
	}
	if _, err := (Importer{Cache: NewCache(t.TempDir())}).Import(dir, Platform{OS: "linux", Arch: "riscv64"}); err == nil {
		t.Error("imported for a platform the layout does not have")
	}
}

func TestImportDockerArchive(t *testing.T) {
	r := newTestRegistry(t, nil)
	img := r.image("linux", "amd64", layerTar(t, ent{name: "bin/app", body: "v2", mode: 0o755}))
	tag, _ := name.NewTag("infra/registry:2")
	file := filepath.Join(t.TempDir(), "registry.tar")
	if err := tarball.WriteToFile(file, tag, img); err != nil {
		t.Fatal(err)
	}
	cache := NewCache(t.TempDir())
	dig, err := Importer{Cache: cache}.Import(file, amd64)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(cache.RootfsDir(dig), "bin/app")); string(b) != "v2" {
		t.Errorf("rootfs bin/app = %q", b)
	}
	if _, err := (Importer{Cache: NewCache(t.TempDir())}).Import(file, Platform{OS: "linux", Arch: "arm64"}); err == nil || !strings.Contains(err.Error(), "linux/amd64") {
		t.Errorf("wrong platform: %v", err)
	}
}

// A layout whose blob does not match its digest is refused and leaves
// nothing in the cache.
func TestImportTamperedLayout(t *testing.T) {
	r := newTestRegistry(t, nil)
	img := r.image("linux", "amd64", layerTar(t, ent{name: "bin/app", body: "good", mode: 0o755}))
	dir := filepath.Join(t.TempDir(), "oci")
	lp, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := lp.AppendImage(img); err != nil {
		t.Fatal(err)
	}
	layers, _ := img.Layers()
	ld, _ := layers[0].Digest()
	bad := layerTar(t, ent{name: "bin/app", body: "evil", mode: 0o755})
	if err := os.WriteFile(filepath.Join(dir, "blobs", "sha256", ld.Hex), bad, 0o644); err != nil {
		t.Fatal(err)
	}
	cache := NewCache(t.TempDir())
	if _, err := (Importer{Cache: cache}).Import(dir, amd64); err == nil {
		t.Fatal("tampered layer imported")
	}
	if ds, _ := cache.List(); len(ds) != 0 {
		t.Errorf("cache kept %v", ds)
	}
}
