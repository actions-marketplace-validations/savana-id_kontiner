package image

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
)

// StaticKeychain holds pull credentials per registry host (host[:port]).
// Hosts are compared after CanonicalHost, so "docker.io" also matches
// pulls from index.docker.io.
type StaticKeychain map[string]authn.AuthConfig

// Resolve returns the credentials for res, or anonymous access.
func (k StaticKeychain) Resolve(res authn.Resource) (authn.Authenticator, error) {
	want := CanonicalHost(res.RegistryStr())
	if c, ok := k[want]; ok {
		return authn.FromConfig(c), nil
	}
	for host, c := range k {
		if CanonicalHost(host) == want {
			return authn.FromConfig(c), nil
		}
	}
	return authn.Anonymous, nil
}

// CanonicalHost normalizes a registry host as written in a credentials file
// or a Docker config: scheme and path are dropped, the host is lower-cased,
// and Docker Hub's aliases become index.docker.io (the host
// go-containerregistry reports for docker.io references).
func CanonicalHost(h string) string {
	h = strings.TrimSpace(h)
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	h = strings.ToLower(h)
	switch h {
	case "docker.io", "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		return "index.docker.io"
	}
	return h
}

// ParseCredentials reads pull credentials in Kontiner's format
// ({"registries": {HOST: {"username", "password"}}}) or Docker's config.json
// format ({"auths": {HOST: {"auth" | "username"/"password" | "identitytoken"}}}).
// Credential helpers (credsStore, credHelpers) are not supported: they need
// a program on the node, and their entries hold no secret.
func ParseCredentials(b []byte) (StaticKeychain, error) {
	type entry struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		Auth          string `json:"auth"`
		IdentityToken string `json:"identitytoken"`
		RegistryToken string `json:"registrytoken"`
	}
	var f struct {
		Registries  map[string]entry  `json:"registries"`
		Auths       map[string]entry  `json:"auths"`
		CredsStore  string            `json:"credsStore"`
		CredHelpers map[string]string `json:"credHelpers"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	kc := StaticKeychain{}
	add := func(host string, e entry) error {
		host = CanonicalHost(host)
		if host == "" {
			return errors.New("empty registry host")
		}
		c := authn.AuthConfig{Username: e.Username, Password: e.Password, IdentityToken: e.IdentityToken, RegistryToken: e.RegistryToken}
		if e.Auth != "" {
			raw, err := base64.StdEncoding.DecodeString(e.Auth)
			if err != nil {
				return fmt.Errorf("%s: auth is not base64", host)
			}
			u, p, ok := strings.Cut(string(raw), ":")
			if !ok {
				return fmt.Errorf("%s: auth is not user:password", host)
			}
			c.Username, c.Password = u, p
		}
		if c.Password == "" && c.IdentityToken == "" && c.RegistryToken == "" {
			return fmt.Errorf("%s: no password or token", host)
		}
		if _, dup := kc[host]; dup {
			return fmt.Errorf("%s: credentials given twice", host)
		}
		kc[host] = c
		return nil
	}
	for host, e := range f.Registries {
		if err := add(host, e); err != nil {
			return nil, err
		}
	}
	for host, e := range f.Auths {
		if e.Auth == "" && e.Password == "" && e.IdentityToken == "" && e.RegistryToken == "" && (f.CredsStore != "" || f.CredHelpers[host] != "") {
			continue // kept by a credential helper; reported below if nothing else is usable
		}
		if err := add(host, e); err != nil {
			return nil, err
		}
	}
	if len(kc) == 0 {
		if f.CredsStore != "" || len(f.CredHelpers) > 0 {
			return nil, errors.New("credential helpers (credsStore, credHelpers) are not supported: give the credentials inline")
		}
		return nil, errors.New("no registry credentials")
	}
	return kc, nil
}

// Pull secret keys: a Box Secret named in imagePullSecrets holds either a
// Docker config (key config.json) or one registry's credentials (keys
// registry, username, password).
const (
	PullSecretConfigKey   = "config.json"
	PullSecretRegistryKey = "registry"
	PullSecretUsernameKey = "username"
	PullSecretPasswordKey = "password"
)

// PullSecretCredentials reads the credentials of one pull Secret.
func PullSecretCredentials(values map[string][]byte) (StaticKeychain, error) {
	if cfg, ok := values[PullSecretConfigKey]; ok {
		return ParseCredentials(cfg)
	}
	host := CanonicalHost(string(values[PullSecretRegistryKey]))
	pass := string(values[PullSecretPasswordKey])
	if host == "" || pass == "" {
		return nil, fmt.Errorf("a pull Secret needs key %s, or keys %s, %s, and %s",
			PullSecretConfigKey, PullSecretRegistryKey, PullSecretUsernameKey, PullSecretPasswordKey)
	}
	return StaticKeychain{host: {Username: strings.TrimSpace(string(values[PullSecretUsernameKey])), Password: pass}}, nil
}

// Merge adds other's hosts that k does not have yet: k wins.
func (k StaticKeychain) Merge(other StaticKeychain) {
	for host, c := range other {
		if _, ok := k[CanonicalHost(host)]; !ok {
			k[CanonicalHost(host)] = c
		}
	}
}

// FileKeychain reads a credentials file (see ParseCredentials) on every
// resolve, so a change takes effect on the next pull without restarting
// the agent. A missing file means anonymous pulls. The file must not be
// readable by group or others.
type FileKeychain struct{ Path string }

// Load returns the file's credentials; nil when there is no file.
func (k FileKeychain) Load() (StaticKeychain, error) {
	fi, err := os.Stat(k.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds credentials and must not be readable by group or others (chmod 600)", k.Path)
	}
	b, err := os.ReadFile(k.Path)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil, nil
	}
	kc, err := ParseCredentials(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", k.Path, err)
	}
	return kc, nil
}

func (k FileKeychain) Resolve(res authn.Resource) (authn.Authenticator, error) {
	kc, err := k.Load()
	if err != nil || kc == nil {
		return authn.Anonymous, err
	}
	return kc.Resolve(res)
}

type credentialsKey struct{}

// WithCredentials returns a context whose pulls through a Registry try kc
// before the Registry's own Keychain: a workload's pull Secrets go first,
// the node's credentials file is the fallback.
func WithCredentials(ctx context.Context, kc StaticKeychain) context.Context {
	if len(kc) == 0 {
		return ctx
	}
	return context.WithValue(ctx, credentialsKey{}, kc)
}

// CredentialsFrom returns the credentials WithCredentials attached to ctx.
func CredentialsFrom(ctx context.Context) StaticKeychain {
	kc, _ := ctx.Value(credentialsKey{}).(StaticKeychain)
	return kc
}
