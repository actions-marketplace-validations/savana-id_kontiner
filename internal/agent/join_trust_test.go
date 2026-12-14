package agent

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
)

// countingLab counts enrollment requests that reach the master's handler.
func countingLab(t *testing.T) (*lab, *atomic.Int32) {
	var hits atomic.Int32
	l := newLabWith(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/enroll" {
				hits.Add(1)
			}
			h.ServeHTTP(w, r)
		})
	})
	return l, &hits
}

// serveWithCert starts a TLS server with a cluster-signed certificate for the
// given names/IPs, in front of h.
func serveWithCert(t *testing.T, l *lab, dns []string, ips []net.IP, h http.Handler) *httptest.Server {
	t.Helper()
	certPEM, keyPEM, err := l.m.CA.IssueServer("kontiner-api", dns, ips)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := api.TLSConfig(l.m.CA, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// A certificate signed by the pinned CA but issued for another endpoint is
// refused, for an IP address (no SNI) and for a host name, before the token
// is sent.
func TestJoinPinChecksEndpointIdentity(t *testing.T) {
	l, hits := countingLab(t)
	tok, err := l.m.IssueEnrollmentToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other := serveWithCert(t, l, []string{"other.example"}, []net.IP{net.ParseIP("10.9.9.9")}, l.srv.Config.Handler)
	_, port, _ := net.SplitHostPort(other.Listener.Addr().String())
	for _, server := range []string{"https://127.0.0.1:" + port, "https://localhost:" + port} {
		for _, mode := range []string{"fingerprint", "ca-file"} {
			o := JoinOptions{Server: server, Token: tok, NodeName: "w1", DataDir: t.TempDir(), Arch: "amd64"}
			if mode == "fingerprint" {
				o.CAFinger = ca.Fingerprint(l.m.CA.Cert)
			} else {
				o.CAPEM = l.m.CA.CertPEM()
			}
			err := Join(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), "certificate") {
				t.Errorf("%s via %s: err = %v, want a certificate error", server, mode, err)
			}
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("enroll handler reached %d times with a wrong endpoint identity", n)
	}
	// The token is still unused: the right endpoint accepts it.
	if err := l.join("w1", t.TempDir(), func(o *JoinOptions) { o.Token = tok }); err != nil {
		t.Fatalf("join at the right endpoint: %v", err)
	}
}

func TestJoinWrongPinSendsNoToken(t *testing.T) {
	l, hits := countingLab(t)
	other, err := ca.Generate("other")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.join("w1", t.TempDir(), func(o *JoinOptions) { o.CAFinger = ca.Fingerprint(other.Cert) }); err == nil {
		t.Fatal("join with a wrong fingerprint succeeded")
	}
	if err := l.join("w1", t.TempDir(), func(o *JoinOptions) { o.CAFinger, o.CAPEM = "", other.CertPEM() }); err == nil {
		t.Fatal("join with a wrong CA file succeeded")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("enroll handler reached %d times with a wrong pin", n)
	}
}

// A redirect, even to the real master, is not followed: the token goes only
// to the server the operator named.
func TestJoinRefusesRedirect(t *testing.T) {
	l, hits := countingLab(t)
	tok, err := l.m.IssueEnrollmentToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	redir := serveWithCert(t, l, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, l.srv.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
	err = l.join("w1", t.TempDir(), func(o *JoinOptions) { o.Server, o.Token = redir.URL, tok })
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("join through a redirect: err = %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("redirect followed: enroll handler reached %d times", n)
	}
}

func TestJoinValidatesInput(t *testing.T) {
	l, hits := countingLab(t)
	for _, name := range []string{"../evil", "a/b", "W1", "", "..", "x..y"} {
		dir := t.TempDir()
		err := l.join(name, dir, nil)
		if err == nil || !strings.Contains(err.Error(), "node name") {
			t.Errorf("name %q: err = %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "pki")); !os.IsNotExist(err) {
			t.Errorf("name %q: pki dir created (%v)", name, err)
		}
	}
	for _, server := range []string{
		strings.Replace(l.srv.URL, "https://", "https://user:pw@", 1),
		l.srv.URL + "/api",
		l.srv.URL + "?x=1",
		"https://",
		"ftp://127.0.0.1",
	} {
		if err := l.join("w1", t.TempDir(), func(o *JoinOptions) { o.Server = server }); err == nil || !strings.Contains(err.Error(), "--server") {
			t.Errorf("server %q: err = %v", server, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("enroll handler reached %d times with invalid input", n)
	}
	// A trailing slash is fine and is not stored.
	dir := t.TempDir()
	if err := l.join("w1", dir, func(o *JoinOptions) { o.Server += "/" }); err != nil {
		t.Fatal(err)
	}
	if c, _ := LoadCluster(dir); c.Server != l.srv.URL {
		t.Errorf("stored server = %q, want %q", c.Server, l.srv.URL)
	}
}

// The longest legal node name (253 bytes, labels of 63) joins and syncs; its
// pending key file name stays short.
func TestJoinLongestNodeName(t *testing.T) {
	l := newLab(t)
	label := strings.Repeat("a", 63)
	name := label + "." + label + "." + label + "." + strings.Repeat("b", 61)
	if len(name) != 253 {
		t.Fatalf("name is %d bytes", len(name))
	}
	if n := len(filepath.Base(pendingPath("/x", name))); n > 255 {
		t.Fatalf("pending key file name is %d bytes", n)
	}
	dir := t.TempDir()
	if err := l.join(name, dir, nil); err != nil {
		t.Fatalf("join: %v", err)
	}
	if _, err := l.m.Nodes.Get(name); err != nil {
		t.Fatalf("node not registered: %v", err)
	}
	s := syncerFor(t, dir, newFakeExec(), &bytes.Buffer{})
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// A name one byte longer, or with a 64-byte label, is refused.
	for _, bad := range []string{name + "b", strings.Repeat("c", 64)} {
		if err := l.join(bad, t.TempDir(), nil); err == nil {
			t.Errorf("%d-byte name accepted", len(bad))
		}
	}
}

// While one join holds the data dir, another is refused before it touches
// the pending key.
func TestJoinSerializedPerDataDir(t *testing.T) {
	l := newLab(t)
	dir := t.TempDir()
	unlock, err := joinLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.join("w1", dir, nil); !errors.Is(err, ErrJoinInProgress) {
		t.Fatalf("concurrent join: %v", err)
	}
	if _, err := os.Stat(pendingPath(dir, "w1")); !os.IsNotExist(err) {
		t.Errorf("pending key written by the refused join: %v", err)
	}
	unlock()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatalf("join after the lock is released: %v", err)
	}
}
