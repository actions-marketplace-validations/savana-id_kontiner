// Package registryauth is the authorizing front of Kontiner's private
// registry. CNCF Distribution's htpasswd auth gives every user full access,
// so the registry listens on loopback only and this HTTPS proxy enforces
// roles: "push" (CI) may read and write, "pull" (workers) may only read.
// Secrets are random and generated here, so they are stored as SHA-256
// hashes (like enrollment tokens); credentials are never forwarded upstream.
package registryauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Roles.
const (
	RolePush = "push"
	RolePull = "pull"
)

// User is one stored credential.
type User struct {
	Role      string    `json:"role"`
	Hash      string    `json:"hash"` // sha256:<hex> of the secret
	CreatedAt time.Time `json:"createdAt"`
}

type usersFile struct {
	Users map[string]User `json:"users"`
}

var userNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,62}[a-z0-9])?$`)

// Store is the users file, safe for the CLI and the proxy at once: writes
// are atomic (temp + rename) under an exclusive flock.
type Store struct{ Path string }

func (s Store) lock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// Load reads the users (none when the file does not exist).
func (s Store) Load() (map[string]User, error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]User{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f usersFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path, err)
	}
	if f.Users == nil {
		f.Users = map[string]User{}
	}
	return f.Users, nil
}

func (s Store) save(users map[string]User) error {
	b, err := json.MarshalIndent(usersFile{Users: users}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), ".users-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Add creates a user and returns its secret, shown once. Re-adding an
// existing user is refused (use Rotate).
func (s Store) Add(name, role string) (string, error) {
	return s.put(name, role, false)
}

// Rotate replaces an existing user's secret (and role).
func (s Store) Rotate(name, role string) (string, error) {
	return s.put(name, role, true)
}

func (s Store) put(name, role string, replace bool) (string, error) {
	if !userNameRE.MatchString(name) {
		return "", fmt.Errorf("invalid user name %q: lowercase letters, digits, '.', '_', '-' (1-64 chars)", name)
	}
	if role != RolePush && role != RolePull {
		return "", fmt.Errorf("role must be %q or %q", RolePush, RolePull)
	}
	unlock, err := s.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	users, err := s.Load()
	if err != nil {
		return "", err
	}
	if _, exists := users[name]; exists != replace {
		if exists {
			return "", fmt.Errorf("user %q exists (rotate its secret instead)", name)
		}
		return "", fmt.Errorf("user %q does not exist", name)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(b)
	users[name] = User{Role: role, Hash: hashSecret(secret), CreatedAt: time.Now().UTC()}
	return secret, s.save(users)
}

// Remove deletes a user.
func (s Store) Remove(name string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	users, err := s.Load()
	if err != nil {
		return err
	}
	if _, ok := users[name]; !ok {
		return fmt.Errorf("user %q does not exist", name)
	}
	delete(users, name)
	return s.save(users)
}

// List returns user names and roles, sorted.
func (s Store) List() ([][2]string, error) {
	users, err := s.Load()
	if err != nil {
		return nil, err
	}
	var out [][2]string
	for n, u := range users {
		out = append(out, [2]string{n, u.Role})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out, nil
}

// Proxy authorizes registry requests and forwards them to Upstream.
type Proxy struct {
	Store    Store
	Upstream *url.URL // e.g. http://127.0.0.1:5001
	// Transport reaches Upstream (default http.DefaultTransport); the agent
	// dials into the registry container's network namespace.
	Transport http.RoundTripper
	Log       io.Writer

	mu     sync.Mutex
	logMu  sync.Mutex
	users  map[string]User
	loaded time.Time // users file mtime
	rp     *httputil.ReverseProxy
}

// users reloads the file when it changed, so added or removed users take
// effect without a restart. A file that cannot be read denies everyone.
func (p *Proxy) currentUsers() map[string]User {
	p.mu.Lock()
	defer p.mu.Unlock()
	fi, err := os.Stat(p.Store.Path)
	if err != nil {
		p.users, p.loaded = nil, time.Time{}
		return nil
	}
	if p.users != nil && fi.ModTime().Equal(p.loaded) {
		return p.users
	}
	users, err := p.Store.Load()
	if err != nil {
		p.logf("users file unreadable, denying all: %v", err)
		p.users, p.loaded = nil, time.Time{}
		return nil
	}
	p.users, p.loaded = users, fi.ModTime()
	return users
}

func (p *Proxy) logf(format string, args ...any) {
	if p.Log != nil {
		p.logMu.Lock()
		defer p.logMu.Unlock()
		fmt.Fprintf(p.Log, "registry: "+format+"\n", args...)
	}
}

// authenticate returns the user's name and role, or "" when the request
// carries no valid credentials.
func (p *Proxy) authenticate(r *http.Request) (string, string) {
	name, secret, ok := r.BasicAuth()
	if !ok {
		return "", ""
	}
	u, found := p.currentUsers()[name]
	// Compare against a fixed hash when the user is unknown, so timing does
	// not reveal which names exist.
	want := u.Hash
	if !found {
		want = hashSecret("\x00unknown")
	}
	if subtle.ConstantTimeCompare([]byte(hashSecret(secret)), []byte(want)) != 1 || !found {
		return "", ""
	}
	return name, u.Role
}

func registryError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="kontiner-registry"`)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": msg}}})
}

// ServeHTTP enforces: only /v2/ is served; every request is authenticated;
// the pull role may only GET and HEAD.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v2" && !strings.HasPrefix(r.URL.Path, "/v2/") {
		http.NotFound(w, r)
		return
	}
	user, role := p.authenticate(r)
	if user == "" {
		registryError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if role != RolePush && !read {
		p.logf("denied %s %s %s (role %s)", user, r.Method, r.URL.Path, role)
		registryError(w, http.StatusForbidden, "DENIED", "this credential may only pull")
		return
	}
	if !read {
		p.logf("%s %s %s", user, r.Method, r.URL.Path) // audit writes
	}
	p.mu.Lock()
	if p.rp == nil {
		target := p.Upstream
		p.rp = &httputil.ReverseProxy{Transport: p.Transport, Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host // upload Locations name the public host
			pr.SetXForwarded()
			pr.Out.Header.Del("Authorization")
		}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.logf("upstream unavailable for %s %s: %v", r.Method, r.URL.Path, err)
			w.Header().Set("Retry-After", "5")
			registryError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry is not running on this worker yet")
		}}
	}
	rp := p.rp
	p.mu.Unlock()
	rp.ServeHTTP(w, r)
}
