package executor

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/registryauth"
	"github.com/savana-id/kontiner/internal/standalone"
)

// TestRegistrySmoke is the KON-1.3 acceptance on a real worker: the
// registry image is imported from a file (no registry reachable: its
// reference names an invalid host) and runs as a bootstrap container
// without a master, in its own network namespace; the HTTPS front reaches
// it only from inside that namespace. CI pushes with its push credential,
// a worker pulls with its pull credential, the pull credential cannot push,
// and the pushed blobs live in the registry's volume. Same requirements as
// TestRuncSmoke; the registry is a stand-in built from
// go-containerregistry (testdata/registryapp).
func TestRegistrySmoke(t *testing.T) {
	env := newSmokeEnv(t)

	// The registry image, as `skopeo copy … oci:DIR` would deliver it.
	img := registryAppImage(t)
	ociDir := filepath.Join(env.dir, "registry-oci")
	lp, err := layout.Write(ociDir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := lp.AppendImage(img); err != nil {
		t.Fatal(err)
	}
	dig, err := image.Importer{Cache: env.cache, Shift: env.shift}.Import(ociDir, image.CurrentPlatform())
	if err != nil {
		t.Fatal(err)
	}

	boot := filepath.Join(env.dir, "bootstrap")
	if err := os.MkdirAll(boot, 0o700); err != nil {
		t.Fatal(err)
	}
	doc := registrySmokeBox("registry.invalid.example/kontiner/registry@" + dig.String())
	if err := os.WriteFile(filepath.Join(boot, "kontiner-registry.yaml"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &standalone.Controller{Dir: boot, Exec: env.e, Node: "smoke", Interval: 200 * time.Millisecond, Log: env.log, Name: "bootstrap"}
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	var regID string
	deadline := time.Now().Add(90 * time.Second)
	for regID == "" && time.Now().Before(deadline) {
		for _, st := range env.e.Instances() {
			if st.Phase == instance.PhaseReady {
				regID = st.InstanceID
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if regID == "" {
		t.Fatalf("registry not ready; log:\n%s", env.log.String())
	}

	// The front: credentials checked here, registry reached in its netns.
	store := registryauth.Store{Path: filepath.Join(env.dir, "registry", "users.json")}
	ciSecret, _ := store.Add("ci", registryauth.RolePush)
	wSecret, _ := store.Add("w1", registryauth.RolePull)
	front := httptest.NewTLSServer(&registryauth.Proxy{
		Store: store, Upstream: &url.URL{Scheme: "http", Host: "registry.bootstrap"}, Log: env.log,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return env.e.Dial(ctx, regID, 5000)
		}},
	})
	defer front.Close()
	host := strings.TrimPrefix(front.URL, "https://")
	// The registry is not published on the host.
	if c, err := net.DialTimeout("tcp", "127.0.0.1:5000", time.Second); err == nil {
		c.Close()
		t.Error("something answers on the host's 127.0.0.1:5000; the registry must stay in its namespace")
	}

	app, err := remote.Image(mustTag(t, env.host+"/smoke/app:1"), remote.WithTransport(insecureTransport()))
	if err != nil {
		t.Fatal(err)
	}
	push := func(user, secret, tag string) error {
		return remote.Write(mustTag(t, host+"/team/app:"+tag), app,
			remote.WithTransport(front.Client().Transport), remote.WithAuth(&authn.Basic{Username: user, Password: secret}))
	}
	if err := push("ci", ciSecret, "1"); err != nil {
		t.Fatalf("CI push: %v", err)
	}
	if err := push("w1", wSecret, "evil"); err == nil {
		t.Error("the pull credential pushed")
	}
	reg := image.Registry{Transport: front.Client().Transport, Keychain: image.StaticKeychain{host: {Username: "w1", Password: wSecret}}}
	ref, _ := image.ParseReference(host + "/team/app:1")
	cache := image.NewCache(filepath.Join(env.dir, "pull-cache"))
	pulled, err := image.Puller{Resolver: reg, Fetcher: reg, Cache: cache}.Ensure(ctx, ref, image.CurrentPlatform())
	if err != nil {
		t.Fatalf("worker pull: %v", err)
	}
	if want, _ := app.Digest(); pulled.String() != want.String() {
		t.Errorf("pulled %s, pushed %s", pulled, want)
	}
	if _, err := os.Stat(filepath.Join(cache.RootfsDir(pulled), "bin/app")); err != nil {
		t.Errorf("pulled rootfs: %v", err)
	}
	anon := image.Registry{Transport: front.Client().Transport}
	if _, err := anon.Resolve(ctx, ref, image.CurrentPlatform()); err == nil {
		t.Error("anonymous pull allowed")
	}
	// Blobs are in the registry's volume.
	layers, _ := app.Layers()
	ld, _ := layers[0].Digest()
	vol := filepath.Join(env.dir, "volumes")
	found := false
	filepath.Walk(vol, func(p string, fi os.FileInfo, err error) error {
		if err == nil && strings.Contains(p, ld.Hex) {
			found = true
		}
		return nil
	})
	if !found {
		t.Errorf("layer %s not stored under %s", ld, vol)
	}
	cancel()
	<-done
}

func mustTag(t *testing.T, s string) name.Tag {
	t.Helper()
	tag, err := name.NewTag(s)
	if err != nil {
		t.Fatal(err)
	}
	return tag
}

func insecureTransport() http.RoundTripper {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig.InsecureSkipVerify = true
	return tr
}

func registrySmokeBox(img string) string {
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: kontiner-registry}
spec:
  members:
    - {kind: Workload, name: registry}
    - {kind: Volume, name: kontiner-registry-data}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: registry}
spec:
  image: ` + img + `
  replicas: 1
  resources: {requests: {cpu: 250m, memory: 256Mi}}
  volumes: [{name: kontiner-registry-data, mountPath: /var/lib/registry}]
  readiness: {path: /v2/, port: 5000}
`
}

func TestRegistrySmokeBoxParses(t *testing.T) {
	if _, err := manifest.Parse(strings.NewReader(registrySmokeBox("registry.invalid.example/kontiner/registry@sha256:" + strings.Repeat("a", 64)))); err != nil {
		t.Fatal(err)
	}
}

// registryAppImage builds testdata/registryapp statically into an image.
func registryAppImage(t *testing.T) v1.Image {
	t.Helper()
	out := filepath.Join(t.TempDir(), "registry")
	cmd := exec.Command(filepath.Join(goruntime.GOROOT(), "bin", "go"), "build", "-o", out, "./testdata/registryapp")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build registry app: %v\n%s", err, b)
	}
	bin, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(h *tar.Header, body []byte) {
		h.Size = int64(len(body))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write(body)
	}
	for _, d := range []string{"bin/", "etc/", "tmp/", "proc/", "sys/", "dev/", "var/", "var/lib/", "var/lib/registry/"} {
		add(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o755}, nil)
	}
	add(&tar.Header{Name: "bin/registry", Typeflag: tar.TypeReg, Mode: 0o755}, bin)
	tw.Close()
	data := buf.Bytes()
	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: goruntime.GOARCH,
		Config: v1.Config{Entrypoint: []string{"/bin/registry"}}})
	if err != nil {
		t.Fatal(err)
	}
	img, err = mutate.AppendLayers(img, l)
	if err != nil {
		t.Fatal(err)
	}
	return img
}
