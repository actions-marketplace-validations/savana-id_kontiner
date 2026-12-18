package image

import (
	"context"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

func authFor(t *testing.T, kc authn.Keychain, host string) authn.AuthConfig {
	t.Helper()
	reg, err := name.NewRegistry(host)
	if err != nil {
		t.Fatal(err)
	}
	a, err := kc.Resolve(reg)
	if err != nil {
		t.Fatal(err)
	}
	if a == authn.Anonymous {
		return authn.AuthConfig{}
	}
	cfg, err := a.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	return *cfg
}

func TestParseCredentials(t *testing.T) {
	auth := base64.StdEncoding.EncodeToString([]byte("bot:tok:with:colons"))
	kc, err := ParseCredentials([]byte(`{
		"registries": {"Registry.Lab.Example:5000": {"username": "worker", "password": "s3cret"}},
		"auths": {
			"https://index.docker.io/v1/": {"auth": "` + auth + `"},
			"ghcr.io": {"username": "gh", "password": "ghp"},
			"keep.example": {"identitytoken": "idt"}
		}}`))
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]authn.AuthConfig{
		"registry.lab.example:5000": {Username: "worker", Password: "s3cret"},
		"docker.io":                 {Username: "bot", Password: "tok:with:colons"},
		"index.docker.io":           {Username: "bot", Password: "tok:with:colons"},
		"ghcr.io":                   {Username: "gh", Password: "ghp"},
		"keep.example":              {IdentityToken: "idt"},
		"other.example":             {},
	} {
		if got := authFor(t, kc, host); got != want {
			t.Errorf("%s: %+v, want %+v", host, got, want)
		}
	}
	for _, bad := range []string{
		`{}`,
		`{"auths": {"ghcr.io": {"auth": "!!"}}}`,
		`{"auths": {"ghcr.io": {"username": "x"}}}`,
		`{"credsStore": "desktop", "auths": {"ghcr.io": {}}}`,
		`{"registries": {"docker.io": {"password": "a"}}, "auths": {"index.docker.io": {"password": "b"}}}`,
	} {
		if _, err := ParseCredentials([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, err := ParseCredentials([]byte(`{"credsStore": "desktop", "auths": {"ghcr.io": {}}}`)); err == nil || !strings.Contains(err.Error(), "credential helpers") {
		t.Errorf("credential helper error = %v", err)
	}
	// Helper entries are skipped when inline credentials remain.
	kc, err = ParseCredentials([]byte(`{"credsStore": "desktop", "auths": {"ghcr.io": {}, "quay.io": {"password": "q"}}}`))
	if err != nil || len(kc) != 1 {
		t.Errorf("mixed helper config: %v %v", kc, err)
	}
}

func TestPullSecretCredentials(t *testing.T) {
	kc, err := PullSecretCredentials(map[string][]byte{"registry": []byte("ghcr.io\n"), "username": []byte("bot\n"), "password": []byte("tok")})
	if err != nil {
		t.Fatal(err)
	}
	if got := authFor(t, kc, "ghcr.io"); got.Username != "bot" || got.Password != "tok" {
		t.Errorf("simple form: %+v", got)
	}
	kc, err = PullSecretCredentials(map[string][]byte{"config.json": []byte(`{"auths": {"docker.io": {"username": "u", "password": "p"}}}`)})
	if err != nil || authFor(t, kc, "index.docker.io").Password != "p" {
		t.Errorf("config.json form: %v %v", kc, err)
	}
	if _, err := PullSecretCredentials(map[string][]byte{"registry": []byte("ghcr.io")}); err == nil {
		t.Error("Secret without password accepted")
	}
}

func TestFileKeychainReloads(t *testing.T) {
	p := filepath.Join(t.TempDir(), "registry-auth.json")
	kc := FileKeychain{Path: p}
	if got := authFor(t, kc, "ghcr.io"); got != (authn.AuthConfig{}) {
		t.Errorf("no file: %+v", got)
	}
	os.WriteFile(p, []byte(`{"registries": {"ghcr.io": {"username": "a", "password": "1"}}}`), 0o600)
	if got := authFor(t, kc, "ghcr.io"); got.Password != "1" {
		t.Errorf("first: %+v", got)
	}
	os.WriteFile(p, []byte(`{"registries": {"ghcr.io": {"username": "a", "password": "2"}}}`), 0o600)
	if got := authFor(t, kc, "ghcr.io"); got.Password != "2" {
		t.Errorf("not reloaded: %+v", got)
	}
	os.Chmod(p, 0o644)
	reg, _ := name.NewRegistry("ghcr.io")
	if _, err := kc.Resolve(reg); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("world-readable file: %v", err)
	}
}

// A workload's credentials go before the node's; the node's cover other hosts.
func TestRegistryWithCredentials(t *testing.T) {
	r := newTestRegistry(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			u, p, _ := req.BasicAuth()
			if !(u == "ci" && p == "push-secret") && !(u == "box" && p == "box-secret") {
				w.Header().Set("WWW-Authenticate", `Basic realm="kontiner"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, req)
		})
	})
	r.push_ = &authn.Basic{Username: "ci", Password: "push-secret"}
	r.push("private:1", r.image("linux", "amd64", layerTar(t, ent{name: "f", body: "x"})))
	reg := r.client()
	reg.Keychain = StaticKeychain{r.host: {Username: "node", Password: "stale"}}
	if _, err := reg.Resolve(context.Background(), r.ref("private:1"), amd64); err == nil {
		t.Fatal("stale node credentials accepted")
	}
	ctx := WithCredentials(context.Background(), StaticKeychain{r.host: {Username: "box", Password: "box-secret"}})
	if _, err := (Puller{Resolver: reg, Fetcher: reg, Cache: NewCache(t.TempDir())}).Ensure(ctx, r.ref("private:1"), amd64); err != nil {
		t.Fatalf("pull with workload credentials: %v", err)
	}
	// Workload credentials for another host leave the node's in charge.
	reg.Keychain = StaticKeychain{r.host: {Username: "box", Password: "box-secret"}}
	ctx = WithCredentials(context.Background(), StaticKeychain{"ghcr.io": {Username: "x", Password: "y"}})
	if _, err := reg.Resolve(ctx, r.ref("private:1"), amd64); err != nil {
		t.Errorf("node fallback: %v", err)
	}
}
