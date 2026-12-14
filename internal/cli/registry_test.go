package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/registryauth"
)

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestImportThenRegistryInit(t *testing.T) {
	data := t.TempDir()
	img, err := random.Image(128, 1)
	if err != nil {
		t.Fatal(err)
	}
	cf, _ := img.ConfigFile()
	cf = cf.DeepCopy()
	plat := image.CurrentPlatform()
	cf.OS, cf.Architecture, cf.Variant = plat.OS, plat.Arch, plat.Variant
	img, _ = mutate.ConfigFile(img, cf)
	archive := filepath.Join(t.TempDir(), "registry.tar")
	tag, _ := name.NewTag("distribution/registry:3")
	if err := tarball.WriteToFile(archive, tag, img); err != nil {
		t.Fatal(err)
	}
	// --userns=false: the test is not root, so the cache keeps file owners.
	code, out, errOut := runCLI(t, "image", "import", "--data-dir", data, "--userns=false", archive)
	if code != 0 {
		t.Fatalf("import: %d %s", code, errOut)
	}
	dig := strings.TrimSpace(out)
	if !strings.HasPrefix(dig, "sha256:") {
		t.Fatalf("import printed %q", out)
	}

	code, _, errOut = runCLI(t, "registry", "init", "--data-dir", data, "--image", "registry.lab.example/distribution/registry:3", "--cert", "c.pem", "--key", "k.pem")
	if code != 1 || !strings.Contains(errOut, "pinned by digest") {
		t.Errorf("tag-only image: %d %s", code, errOut)
	}
	ref := "registry.lab.example/distribution/registry@" + dig
	code, out, errOut = runCLI(t, "registry", "init", "--data-dir", data, "--userns=false", "--image", ref, "--cert", "c.pem", "--key", "k.pem", "--listen", ":5443")
	if code != 0 {
		t.Fatalf("init: %d %s", code, errOut)
	}
	if strings.Contains(out, "not in the local image cache") {
		t.Errorf("imported image reported missing:\n%s", out)
	}
	b, err := os.ReadFile(filepath.Join(data, bootstrapDir, registryBox+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := manifest.Parse(bytes.NewReader(b))
	if err != nil || len(bundle.Workloads) != 1 || bundle.Workloads[0].Spec.Image != ref {
		t.Fatalf("bootstrap manifest: %v\n%s", err, b)
	}
	f, ok, err := registryauth.LoadFront(filepath.Join(data, "registry", registryFrontFile))
	if err != nil || !ok || f.Listen != ":5443" || !filepath.IsAbs(f.CertFile) || f.Box != registryBox || f.Port != registryPort {
		t.Errorf("front = %+v ok=%v err=%v", f, ok, err)
	}
	for _, p := range []string{filepath.Join(data, "registry", registryFrontFile), filepath.Join(data, bootstrapDir, registryBox+".yaml")} {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v", p, fi.Mode().Perm())
		}
	}
}

func TestRegistryUserCommands(t *testing.T) {
	data := t.TempDir()
	code, secret, errOut := runCLI(t, "registry", "user", "add", "ci", "--role", "push", "--data-dir", data)
	if code != 0 || len(strings.TrimSpace(secret)) < 40 || !strings.Contains(errOut, "shown once") {
		t.Fatalf("add: %d %q %s", code, secret, errOut)
	}
	if code, _, _ := runCLI(t, "registry", "user", "add", "w1", "--data-dir", data); code != 0 {
		t.Fatal("add pull user")
	}
	if code, _, errOut := runCLI(t, "registry", "user", "add", "ci", "--data-dir", data); code != 1 || !strings.Contains(errOut, "exists") {
		t.Errorf("duplicate: %d %s", code, errOut)
	}
	_, out, _ := runCLI(t, "registry", "user", "list", "--data-dir", data)
	if out != "ci\tpush\nw1\tpull\n" {
		t.Errorf("list:\n%s", out)
	}
	if code, _, _ := runCLI(t, "registry", "user", "remove", "w1", "--data-dir", data); code != 0 {
		t.Error("remove")
	}
	if code, _, _ := runCLI(t, "registry", "user", "add", "--data-dir", data); code != 2 {
		t.Error("add without a name")
	}
	if strings.Contains(readFile(t, filepath.Join(data, "registry", registryUsersFile)), strings.TrimSpace(secret)) {
		t.Error("secret stored in plain text")
	}
}

func readFile(t *testing.T, p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
