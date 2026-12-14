package image

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

type testRegistry struct {
	push_ authn.Authenticator // CI credentials for pushes; nil = anonymous
	t     *testing.T
	srv   *httptest.Server
	host  string
	plain atomic.Int32 // requests that arrived without TLS
}

// newTestRegistry serves an in-memory registry over TLS only, on 127.0.0.1:
// an address go-containerregistry would talk plain HTTP to by default.
func newTestRegistry(t *testing.T, wrap func(http.Handler) http.Handler) *testRegistry {
	r := &testRegistry{t: t}
	h := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	if wrap != nil {
		h = wrap(h)
	}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.TLS == nil {
			r.plain.Add(1)
		}
		h.ServeHTTP(w, req)
	}))
	t.Cleanup(r.srv.Close)
	r.host = strings.TrimPrefix(r.srv.URL, "https://")
	return r
}

func (r *testRegistry) client() Registry {
	return Registry{Transport: r.srv.Client().Transport}
}

func (r *testRegistry) image(os_, arch string, layers ...[]byte) v1.Image {
	r.t.Helper()
	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: os_, Architecture: arch,
		Config: v1.Config{Entrypoint: []string{"/bin/app"}, Cmd: []string{"--serve"}, Env: []string{"A=1"}, WorkingDir: "/srv", User: "1000:1000"}})
	if err != nil {
		r.t.Fatal(err)
	}
	for _, l := range layers {
		b := l
		layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil })
		if err != nil {
			r.t.Fatal(err)
		}
		if img, err = mutate.AppendLayers(img, layer); err != nil {
			r.t.Fatal(err)
		}
	}
	return img
}

func (r *testRegistry) push(ref string, img v1.Image) Digest {
	r.t.Helper()
	tag, err := name.NewTag(r.host+"/"+ref, name.Insecure)
	if err != nil {
		r.t.Fatal(err)
	}
	auth := r.push_
	if auth == nil {
		auth = authn.Anonymous
	}
	if err := remote.Write(tag, img, remote.WithTransport(httpsOnly{r.srv.Client().Transport}), remote.WithAuth(auth)); err != nil {
		r.t.Fatal(err)
	}
	h, _ := img.Digest()
	d, _ := ParseDigest(h.String())
	return d
}

func (r *testRegistry) ref(s string) Reference {
	r.t.Helper()
	ref, err := ParseReference(r.host + "/" + s)
	if err != nil {
		r.t.Fatal(err)
	}
	return ref
}

var amd64 = Platform{OS: "linux", Arch: "amd64"}

func TestRegistryPullEndToEnd(t *testing.T) {
	r := newTestRegistry(t, nil)
	want := r.push("team/web:1.0", r.image("linux", "amd64",
		layerTar(t, ent{name: "bin/app", body: "v1", mode: 0o755}, ent{name: "etc/old", body: "x"}),
		layerTar(t, ent{name: "etc/.wh.old"}, ent{name: "etc/new", body: "y"})))

	cache := NewCache(t.TempDir())
	p := Puller{Resolver: r.client(), Fetcher: r.client(), Cache: cache}
	dig, err := p.Ensure(context.Background(), r.ref("team/web:1.0"), amd64)
	if err != nil {
		t.Fatal(err)
	}
	if dig != want {
		t.Fatalf("resolved %s, want %s", dig, want)
	}
	root := cache.RootfsDir(dig)
	if b, _ := os.ReadFile(filepath.Join(root, "bin/app")); string(b) != "v1" {
		t.Errorf("bin/app = %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/old")); !os.IsNotExist(err) {
		t.Error("whiteout across layers not applied")
	}
	cfg, err := cache.Config(dig)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Args(), " ") != "/bin/app --serve" || cfg.User != "1000:1000" || cfg.WorkingDir != "/srv" || len(cfg.Env) != 1 {
		t.Errorf("config = %+v", cfg)
	}
	// Pinned by digest: fetched without a tag.
	cache2 := NewCache(t.TempDir())
	pinned := r.ref("team/web@" + want.String())
	if _, err := (Puller{Fetcher: r.client(), Cache: cache2}).Ensure(context.Background(), pinned, amd64); err != nil {
		t.Fatalf("pull by digest: %v", err)
	}
	if n := r.plain.Load(); n != 0 {
		t.Errorf("%d plain-HTTP requests", n)
	}
}

func TestRegistryPlatform(t *testing.T) {
	r := newTestRegistry(t, nil)
	a := r.image("linux", "amd64", layerTar(t, ent{name: "arch", body: "amd64"}))
	b := r.image("linux", "arm64", layerTar(t, ent{name: "arch", body: "arm64"}))
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: a, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: b, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}}},
	)
	tag, _ := name.NewTag(r.host+"/multi:1", name.Insecure)
	if err := remote.WriteIndex(tag, idx, remote.WithTransport(httpsOnly{r.srv.Client().Transport})); err != nil {
		t.Fatal(err)
	}
	for _, plat := range []Platform{amd64, {OS: "linux", Arch: "arm64"}, {OS: "linux", Arch: "arm64", Variant: "v8"}} {
		cache := NewCache(t.TempDir())
		dig, err := (Puller{Resolver: r.client(), Fetcher: r.client(), Cache: cache}).Ensure(context.Background(), r.ref("multi:1"), plat)
		if err != nil {
			t.Fatalf("%s: %v", plat, err)
		}
		if b, _ := os.ReadFile(filepath.Join(cache.RootfsDir(dig), "arch")); string(b) != plat.Arch {
			t.Errorf("%s got the %s image", plat, b)
		}
	}
	// Pinned by the index digest: the platform is selected at fetch.
	ih, _ := idx.Digest()
	id, _ := ParseDigest(ih.String())
	cache := NewCache(t.TempDir())
	if _, err := (Puller{Fetcher: r.client(), Cache: cache}).Ensure(context.Background(), r.ref("multi@"+id.String()), Platform{OS: "linux", Arch: "arm64"}); err != nil {
		t.Fatalf("pull by index digest: %v", err)
	}
	for _, plat := range []Platform{{OS: "linux", Arch: "riscv64"}, {OS: "linux", Arch: "arm64", Variant: "v7"}} {
		if _, err := r.client().Resolve(context.Background(), r.ref("multi:1"), plat); err == nil || !strings.Contains(err.Error(), "no manifest for") {
			t.Errorf("%s: err = %v", plat, err)
		}
	}
	// A single-platform image for another architecture is refused, also
	// when pinned by digest.
	d := r.push("single:1", b)
	for _, ref := range []Reference{r.ref("single:1"), r.ref("single@" + d.String())} {
		cache := NewCache(t.TempDir())
		if _, err := (Puller{Resolver: r.client(), Fetcher: r.client(), Cache: cache}).Ensure(context.Background(), ref, amd64); err == nil || !strings.Contains(err.Error(), "this worker is linux/amd64") {
			t.Errorf("%s: err = %v", ref, err)
		}
		if l, _ := cache.List(); len(l) != 0 {
			t.Errorf("%s: cache entry left: %v", ref, l)
		}
	}
}

func TestRegistryAuth(t *testing.T) {
	r := newTestRegistry(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			// CI may push and pull; the worker may only pull.
			u, p, _ := req.BasicAuth()
			read := req.Method == http.MethodGet || req.Method == http.MethodHead
			if !(u == "ci" && p == "push-secret") && !(read && u == "worker" && p == "pull-secret") {
				w.Header().Set("WWW-Authenticate", `Basic realm="kontiner"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, req)
		})
	})
	r.push_ = &authn.Basic{Username: "ci", Password: "push-secret"}
	r.push("private:1", r.image("linux", "amd64", layerTar(t, ent{name: "f", body: "x"})))
	anon := r.client()
	if _, err := anon.Resolve(context.Background(), r.ref("private:1"), amd64); err == nil {
		t.Error("anonymous pull succeeded")
	}
	withCreds := r.client()
	withCreds.Keychain = StaticKeychain{r.host: {Username: "worker", Password: "pull-secret"}}
	if _, err := (Puller{Resolver: withCreds, Fetcher: withCreds, Cache: NewCache(t.TempDir())}).Ensure(context.Background(), r.ref("private:1"), amd64); err != nil {
		t.Fatalf("pull with credentials: %v", err)
	}
	wrong := r.client()
	wrong.Keychain = StaticKeychain{r.host: authn.AuthConfig{Username: "worker", Password: "nope"}}
	if _, err := wrong.Resolve(context.Background(), r.ref("private:1"), amd64); err == nil {
		t.Error("pull with wrong credentials succeeded")
	}
}

// A blob served with other bytes fails the pull, and nothing stays cached.
func TestRegistryTamperedLayer(t *testing.T) {
	var target atomic.Value
	target.Store("")
	r := newTestRegistry(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if d := target.Load().(string); d != "" && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/blobs/"+d) {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				body := rec.Body.Bytes()
				body[len(body)/2] ^= 0xff
				w.WriteHeader(rec.Code)
				w.Write(body)
				return
			}
			h.ServeHTTP(w, req)
		})
	})
	img := r.image("linux", "amd64", layerTar(t, ent{name: "f", body: strings.Repeat("payload", 100)}))
	dig := r.push("tamper:1", img)
	ls, _ := img.Layers()
	ld, _ := ls[0].Digest()
	target.Store(ld.String())
	cache := NewCache(t.TempDir())
	if _, err := (Puller{Fetcher: r.client(), Cache: cache}).Ensure(context.Background(), r.ref("tamper@"+dig.String()), amd64); err == nil {
		t.Fatal("tampered layer accepted")
	}
	if _, err := os.Stat(cache.Dir(dig)); !os.IsNotExist(err) {
		t.Errorf("partial image left in cache: %v", err)
	}
}

func TestRegistryRefusesNonHTTPS(t *testing.T) {
	if _, err := (Registry{}).Resolve(context.Background(), Reference{Repository: "web", Tag: "1"}, amd64); err == nil || !strings.Contains(err.Error(), "registry host") {
		t.Errorf("reference without host: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, "ftp://registry.example/v2/", nil)
	if _, err := (httpsOnly{http.DefaultTransport}).RoundTrip(req); err == nil {
		t.Error("ftp request sent")
	}
}

// A registry answering plain HTTP on a private/loopback address is never
// used: no request (and so no credential) reaches it.
func TestRegistryNoHTTPDowngrade(t *testing.T) {
	var reached atomic.Int32
	h := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reached.Add(1)
		h.ServeHTTP(w, req)
	}))
	defer plain.Close()
	host := strings.TrimPrefix(plain.URL, "http://")
	img, _ := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64"})
	tag, _ := name.NewTag(host+"/web:1", name.Insecure)
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	reached.Store(0)
	ref, _ := ParseReference(host + "/web:1")
	reg := Registry{Keychain: StaticKeychain{host: {Username: "worker", Password: "pull-secret"}}}
	if _, err := reg.Resolve(context.Background(), ref, amd64); err == nil {
		t.Error("resolved through a plain-HTTP registry")
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d plain-HTTP requests reached the registry", n)
	}
}
