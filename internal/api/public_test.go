package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/master"
)

// publicEnv is the private API env plus a public listener in front of the
// same master, with a server certificate naming only the public IP.
type publicEnv struct {
	*env
	pub     *httptest.Server
	pubTLS  *tls.Config
	pubIP   net.IP
	auditTo *bytes.Buffer
}

func newPublicEnv(t *testing.T) *publicEnv {
	t.Helper()
	e := newEnv(t)
	old := master.RevocationRefresh
	master.RevocationRefresh = 0 // see revocations at once
	t.Cleanup(func() { master.RevocationRefresh = old })
	ip := net.ParseIP("127.0.0.1") // the "public" IP clients dial in this test
	certPEM, keyPEM, _, err := e.m.PublicServerCert(ip, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := PublicTLSConfig(e.m.CA, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{M: e.m}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	var audit bytes.Buffer
	log.SetOutput(&audit)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	srv := httptest.NewUnstartedServer(s.PublicHandler(h, 0))
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &publicEnv{env: e, pub: srv, pubTLS: cfg, pubIP: ip, auditTo: &audit}
}

// identity issues a client certificate valid for life.
func (p *publicEnv) identity(name, role string, life time.Duration) (certPEM, keyPEM []byte) {
	p.t.Helper()
	c, k, err := p.m.CA.IssueClientFor(name, role, life)
	if err != nil {
		p.t.Fatal(err)
	}
	return c, k
}

func (p *publicEnv) call(c *http.Client, method, path string) (int, string, error) {
	req, _ := http.NewRequest(method, p.pub.URL+path, strings.NewReader("{}"))
	res, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, errCode(out), nil
}

func TestPublicListenerRoutesAndRoles(t *testing.T) {
	p := newPublicEnv(t)
	p.join("w1")
	op := p.client(p.identity("alice", ca.RoleOperator, 24*time.Hour))
	ci := p.client(p.identity("ci", ca.RoleDeployer, 24*time.Hour))

	allowed := []struct {
		c            *http.Client
		method, path string
	}{
		{op, "GET", "/api/v1/nodes"},
		{op, "GET", "/api/v1/boxes"},
		{ci, "GET", "/api/v1/boxes"},
		{op, "GET", "/api/v1/operations"},
	}
	for _, a := range allowed {
		if code, ec, err := p.call(a.c, a.method, a.path); err != nil || code != http.StatusOK {
			t.Errorf("%s %s: %d %s %v", a.method, a.path, code, ec, err)
		}
	}
	// Routes not published: the private admin path, worker routes,
	// metrics, secrets, mutations other than apply.
	for _, r := range []struct{ method, path string }{
		{"POST", "/api/v1/enrollment-tokens"},
		{"POST", "/api/v1/enroll"},
		{"GET", "/api/v1/nodes/w1/assignments"},
		{"POST", "/api/v1/nodes/w1/cordon"},
		{"POST", "/api/v1/nodes/w1/fence"},
		{"GET", "/metrics"},
		{"GET", "/api/v1/secrets"},
		{"DELETE", "/api/v1/boxes/shop"},
		{"POST", "/api/v1/operations/op-1/abort"},
		{"POST", "/api/v1/restore-hold/release"},
	} {
		if code, ec, err := p.call(op, r.method, r.path); err != nil || code != http.StatusForbidden || ec != CodeForbidden {
			t.Errorf("internal route %s %s on the public listener: %d %s %v", r.method, r.path, code, ec, err)
		}
	}
	// Only operators and deployers.
	for _, role := range []string{ca.RoleWorker, ca.RoleMonitoring} {
		c := p.client(p.identity("x", role, 24*time.Hour))
		res, err := c.Get(p.pub.URL + "/api/v1/nodes")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "may not use the public listener") {
			t.Errorf("role %s: %d %s", role, res.StatusCode, body)
		}
	}
	// Per-route roles still apply: a deployer may not list nodes.
	if code, _, _ := p.call(ci, "GET", "/api/v1/nodes"); code != http.StatusForbidden {
		t.Errorf("deployer lists nodes: %d", code)
	}
	// Long-lived certificates are refused publicly (fine privately).
	long := p.client(p.identity("bob", ca.RoleOperator, ca.MaxClientValidity))
	if code, _, _ := p.call(long, "GET", "/api/v1/nodes"); code != http.StatusForbidden {
		t.Errorf("long-lived certificate: %d", code)
	}
	if code, _ := p.do(long, "GET", "/api/v1/nodes", nil); code != http.StatusOK {
		t.Errorf("long-lived certificate on the private listener: %d", code)
	}
	// Refusals are audited, without credentials.
	logged := p.auditTo.String()
	if !strings.Contains(logged, "audit: public POST /api/v1/enrollment-tokens -> 403 by alice") ||
		strings.Contains(logged, "BEGIN") || strings.Contains(logged, "PRIVATE") {
		t.Errorf("audit log:\n%s", logged)
	}
}

func TestPublicListenerNeedsAClientCertificateInTheHandshake(t *testing.T) {
	p := newPublicEnv(t)
	// No certificate: the handshake fails, no HTTP is served.
	if _, _, err := p.call(p.client(nil, nil), "GET", "/api/v1/nodes"); err == nil {
		t.Fatal("connected without a client certificate")
	}
	// A certificate from another CA.
	other, err := ca.Generate("other-ca")
	if err != nil {
		t.Fatal(err)
	}
	c, k, err := other.IssueClient("mallory", ca.RoleOperator)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.call(p.client(c, k), "GET", "/api/v1/nodes"); err == nil {
		t.Error("a foreign CA's certificate was accepted")
	}
	// An expired certificate: a public listener whose clock is past its end.
	short := p.client(p.identity("alice", ca.RoleOperator, time.Hour))
	late := p.pubTLS.Clone()
	late.Time = func() time.Time { return time.Now().Add(2 * time.Hour) }
	srv := httptest.NewUnstartedServer(p.pub.Config.Handler)
	srv.TLS = late
	srv.StartTLS()
	defer srv.Close()
	if _, err := short.Get(srv.URL + "/api/v1/nodes"); err == nil {
		t.Error("an expired certificate was accepted")
	}
}

func TestRevokedIdentitiesAreRefusedEverywhere(t *testing.T) {
	p := newPublicEnv(t)
	op := p.client(p.identity("alice", ca.RoleOperator, 24*time.Hour))
	if code, _, _ := p.call(op, "GET", "/api/v1/nodes"); code != http.StatusOK {
		t.Fatalf("before revocation: %d", code)
	}
	if _, err := master.RevokeName(p.m.KV, "alice", "laptop lost", time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, ec, _ := p.call(op, "GET", "/api/v1/nodes"); code != http.StatusUnauthorized || ec != CodeUnauthenticated {
		t.Errorf("revoked on the public listener: %d %s", code, ec)
	}
	if code, _ := p.do(op, "GET", "/api/v1/nodes", nil); code != http.StatusUnauthorized {
		t.Errorf("revoked on the private listener: %d", code)
	}
	// A certificate issued after the revocation (rotation) works.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	fresh := p.client(p.identity("alice", ca.RoleOperator, 24*time.Hour))
	if code, _, _ := p.call(fresh, "GET", "/api/v1/nodes"); code != http.StatusOK {
		t.Errorf("rotated certificate: %d", code)
	}
	// Revoking one certificate leaves the identity's others.
	certPEM, keyPEM := p.identity("carol", ca.RoleOperator, 24*time.Hour)
	other := p.client(p.identity("carol", ca.RoleOperator, 24*time.Hour))
	b, _ := pem.Decode(certPEM)
	cert, _ := x509.ParseCertificate(b.Bytes)
	if _, err := master.RevokeCertificate(p.m.KV, cert, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := p.call(p.client(certPEM, keyPEM), "GET", "/api/v1/nodes"); code != http.StatusUnauthorized {
		t.Errorf("serial-revoked certificate: %d", code)
	}
	if code, _, _ := p.call(other, "GET", "/api/v1/nodes"); code != http.StatusOK {
		t.Errorf("another certificate of the same identity: %d", code)
	}
}

// The CLI client checks the server's IP against the URL, refuses
// redirects, and refuses a private key others can read.
func TestClientChecksIdentityRedirectsAndKeyMode(t *testing.T) {
	p := newPublicEnv(t)
	dir := t.TempDir()
	certPEM, keyPEM := p.identity("alice", ca.RoleOperator, 24*time.Hour)
	os.WriteFile(filepath.Join(dir, "client.crt"), certPEM, 0o644)
	os.WriteFile(filepath.Join(dir, "client.key"), keyPEM, 0o600)
	os.WriteFile(filepath.Join(dir, "ca.crt"), p.m.CA.CertPEM(), 0o644)
	opts := func(server string) client.Options {
		return client.Options{Server: server, CAFile: filepath.Join(dir, "ca.crt"),
			CertFile: filepath.Join(dir, "client.crt"), KeyFile: filepath.Join(dir, "client.key")}
	}
	get := func(server string) error {
		c, err := client.New(opts(server))
		if err != nil {
			return err
		}
		var out any
		return c.JSON(context.Background(), "GET", "/api/v1/nodes", nil, &out)
	}
	if err := get(p.pub.URL); err != nil {
		t.Fatalf("matching IP: %v", err)
	}
	// The public certificate names 127.0.0.1 only: the same listener
	// reached under another name fails verification.
	_, port, _ := net.SplitHostPort(p.pub.Listener.Addr().String())
	if err := get("https://localhost:" + port); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("name not in the certificate: %v", err)
	}
	if _, err := client.New(opts("http://127.0.0.1:" + port)); err == nil {
		t.Error("http:// accepted")
	}
	// A redirect is never followed.
	certR, keyR, err := p.m.CA.IssueServer("redirector", nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	pair, _ := tls.X509KeyPair(certR, keyR)
	red := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://203.0.113.9/steal", http.StatusFound)
	}))
	red.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}
	red.StartTLS()
	defer red.Close()
	if err := get(red.URL); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Errorf("redirect: %v", err)
	}
	// A key readable by others is refused.
	os.Chmod(filepath.Join(dir, "client.key"), 0o644)
	if _, err := client.New(opts(p.pub.URL)); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("key mode 0644: %v", err)
	}
}
