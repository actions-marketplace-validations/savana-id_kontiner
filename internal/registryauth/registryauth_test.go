package registryauth

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/savana-id/kontiner/internal/image"
)

type rig struct {
	t        *testing.T
	store    Store
	proxy    *httptest.Server
	host     string
	authSeen atomic.Int32 // Authorization headers that reached the registry
	upstream *httptest.Server
	ciSecret string
	wSecret  string
	logs     *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	r := &rig{t: t, store: Store{Path: filepath.Join(t.TempDir(), "registry-users.json")}, logs: &bytes.Buffer{}}
	reg := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	r.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			r.authSeen.Add(1)
		}
		reg.ServeHTTP(w, req)
	}))
	t.Cleanup(r.upstream.Close)
	up, _ := url.Parse(r.upstream.URL)
	r.proxy = httptest.NewTLSServer(&Proxy{Store: r.store, Upstream: up, Log: r.logs})
	t.Cleanup(r.proxy.Close)
	r.host = strings.TrimPrefix(r.proxy.URL, "https://")
	var err error
	if r.ciSecret, err = r.store.Add("ci", RolePush); err != nil {
		t.Fatal(err)
	}
	if r.wSecret, err = r.store.Add("worker-a", RolePull); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) push(ref, user, secret string) error {
	img, err := random.Image(256, 2)
	if err != nil {
		r.t.Fatal(err)
	}
	cf, _ := img.ConfigFile()
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", "amd64"
	img, _ = mutate.ConfigFile(img, cf)
	tag, _ := name.NewTag(r.host + "/" + ref)
	opts := []remote.Option{remote.WithTransport(r.proxy.Client().Transport)}
	if user != "" {
		opts = append(opts, remote.WithAuth(&authn.Basic{Username: user, Password: secret}))
	}
	return remote.Write(tag, img, opts...)
}

func (r *rig) pull(ref, user, secret string) error {
	reg := image.Registry{Transport: r.proxy.Client().Transport}
	if user != "" {
		reg.Keychain = image.StaticKeychain{r.host: {Username: user, Password: secret}}
	}
	p, err := image.ParseReference(r.host + "/" + ref)
	if err != nil {
		r.t.Fatal(err)
	}
	_, err = (image.Puller{Resolver: reg, Fetcher: reg, Cache: image.NewCache(r.t.TempDir())}).Ensure(context.Background(), p, image.Platform{OS: "linux", Arch: "amd64"})
	return err
}

// upstreamHas checks the registry directly (behind the proxy).
func (r *rig) upstreamHas(ref string) bool {
	tag, _ := name.NewTag(strings.TrimPrefix(r.upstream.URL, "http://")+"/"+ref, name.Insecure)
	_, err := remote.Head(tag)
	return err == nil
}

func TestPushAndPullRoles(t *testing.T) {
	r := newRig(t)
	if err := r.push("team/web:1", "ci", r.ciSecret); err != nil {
		t.Fatalf("CI push: %v", err)
	}
	if err := r.pull("team/web:1", "worker-a", r.wSecret); err != nil {
		t.Fatalf("worker pull: %v", err)
	}
	if err := r.pull("team/web:1", "ci", r.ciSecret); err != nil {
		t.Errorf("push role cannot pull: %v", err)
	}
	// The worker's credential cannot write.
	err := r.push("team/web:evil", "worker-a", r.wSecret)
	if err == nil || !strings.Contains(err.Error(), "DENIED") {
		t.Errorf("worker push: %v", err)
	}
	if r.upstreamHas("team/web:evil") {
		t.Error("worker push reached the registry")
	}
	if n := r.authSeen.Load(); n != 0 {
		t.Errorf("credentials forwarded to the registry %d times", n)
	}
	if !strings.Contains(r.logs.String(), "ci PUT /v2/team/web/manifests/1") || !strings.Contains(r.logs.String(), "denied worker-a") {
		t.Errorf("audit log:\n%s", r.logs)
	}
}

func TestRejectsBadCredentials(t *testing.T) {
	r := newRig(t)
	if err := r.push("team/web:1", "ci", r.ciSecret); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ user, secret string }{
		{"", ""}, {"worker-a", "wrong"}, {"nobody", r.wSecret}, {"worker-a", r.ciSecret},
	} {
		if err := r.pull("team/web:1", c.user, c.secret); err == nil {
			t.Errorf("pull as %q/%q succeeded", c.user, c.secret)
		}
		if err := r.push("team/web:2", c.user, c.secret); err == nil {
			t.Errorf("push as %q/%q succeeded", c.user, c.secret)
		}
	}
	if r.upstreamHas("team/web:2") {
		t.Error("an unauthenticated push reached the registry")
	}
	// The 401 carries a Basic challenge; only /v2/ is served.
	resp, err := r.proxy.Client().Get(r.proxy.URL + "/v2/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Errorf("/v2/ anonymous: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	// An unknown user is refused even with the placeholder secret used to
	// keep the comparison constant-time.
	req, _ := http.NewRequest(http.MethodGet, r.proxy.URL+"/v2/", nil)
	req.SetBasicAuth("ghost", "\x00unknown")
	resp, err = r.proxy.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unknown user with the placeholder secret: %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodGet, r.proxy.URL+"/debug/vars", nil)
	req.SetBasicAuth("ci", r.ciSecret)
	resp, err = r.proxy.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("non-registry path: %d", resp.StatusCode)
	}
}

// Users added, rotated, or removed by the CLI take effect without a
// restart; an unreadable users file denies everyone.
func TestUserChangesApplyLive(t *testing.T) {
	r := newRig(t)
	if err := r.push("team/web:1", "ci", r.ciSecret); err != nil {
		t.Fatal(err)
	}
	if err := r.pull("team/web:1", "worker-a", r.wSecret); err != nil {
		t.Fatal(err)
	}
	bump := func() { // mtime granularity: make each change visible
		time.Sleep(10 * time.Millisecond)
		now := time.Now()
		os.Chtimes(r.store.Path, now, now)
	}
	newSecret, err := r.store.Rotate("worker-a", RolePull)
	if err != nil {
		t.Fatal(err)
	}
	bump()
	if err := r.pull("team/web:1", "worker-a", r.wSecret); err == nil {
		t.Error("old secret still works after rotation")
	}
	if err := r.pull("team/web:1", "worker-a", newSecret); err != nil {
		t.Errorf("new secret: %v", err)
	}
	if err := r.store.Remove("worker-a"); err != nil {
		t.Fatal(err)
	}
	bump()
	if err := r.pull("team/web:1", "worker-a", newSecret); err == nil {
		t.Error("removed user can still pull")
	}
	os.WriteFile(r.store.Path, []byte("{broken"), 0o600)
	bump()
	if err := r.push("team/web:3", "ci", r.ciSecret); err == nil {
		t.Error("push allowed with an unreadable users file")
	}
}

func TestStore(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "users.json")}
	secret, err := s.Add("ci", RolePush)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("ci", RolePull); err == nil {
		t.Error("duplicate user added")
	}
	if _, err := s.Rotate("ghost", RolePull); err == nil {
		t.Error("rotated a missing user")
	}
	for _, bad := range [][2]string{{"CI", RolePush}, {"a/b", RolePull}, {"", RolePull}, {"ok", "admin"}} {
		if _, err := s.Add(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	b, _ := os.ReadFile(s.Path)
	if strings.Contains(string(b), secret) {
		t.Error("secret stored in plain text")
	}
	if fi, _ := os.Stat(s.Path); fi.Mode().Perm() != 0o600 {
		t.Errorf("users file mode %v", fi.Mode().Perm())
	}
	if len(secret) < 40 {
		t.Errorf("secret too short: %d", len(secret))
	}
	list, _ := s.List()
	if len(list) != 1 || list[0] != [2]string{"ci", RolePush} {
		t.Errorf("list = %v", list)
	}
}

// With the registry down, an authenticated client gets a registry-style
// 503 (retryable), and the cause goes to the agent log.
func TestUpstreamDown(t *testing.T) {
	r := newRig(t)
	r.upstream.Close()
	req, _ := http.NewRequest(http.MethodGet, r.proxy.URL+"/v2/", nil)
	req.SetBasicAuth("worker-a", r.wSecret)
	resp, err := r.proxy.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || !strings.Contains(string(body), "UNAVAILABLE") {
		t.Errorf("%d %q %s", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
	if !strings.Contains(r.logs.String(), "upstream unavailable") {
		t.Errorf("log:\n%s", r.logs)
	}
}
