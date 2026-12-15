package api

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/worker"
)

type env struct {
	t   *testing.T
	m   *master.Master
	srv *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	m, err := master.Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := m.CA.IssueServer("kontiner-api", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := TLSConfig(m.CA, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	h, err := (&Server{M: m}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &env{t: t, m: m, srv: srv}
}

// client returns an HTTPS client trusting the cluster CA, presenting the
// given certificate (none if certPEM is nil).
func (e *env) client(certPEM, keyPEM []byte) *http.Client {
	e.t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(e.m.CA.Cert)
	cfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}
	if certPEM != nil {
		c, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			e.t.Fatal(err)
		}
		cfg.Certificates = []tls.Certificate{c}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 10 * time.Second}
}

func (e *env) role(name, role string) *http.Client {
	e.t.Helper()
	c, k, err := e.m.CA.IssueClient(name, role)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.client(c, k)
}

func (e *env) do(c *http.Client, method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func errCode(out map[string]any) string {
	if e, ok := out["error"].(map[string]any); ok {
		return e["code"].(string)
	}
	return ""
}

// join enrolls a worker over the API and returns a client using its new identity.
func (e *env) join(name string) *http.Client {
	e.t.Helper()
	op := e.role("alice", ca.RoleOperator)
	code, out := e.do(op, "POST", "/api/v1/enrollment-tokens", TokenRequest{TTL: "10m"})
	if code != http.StatusCreated {
		e.t.Fatalf("token: %d %v", code, out)
	}
	keyPEM, csrPEM, _ := worker.GenerateCSR(name)
	code, out = e.do(e.client(nil, nil), "POST", "/api/v1/enroll", EnrollRequest{
		Token: out["token"].(string), Name: name, CSR: string(csrPEM), AgentVersion: version.Version, Arch: "amd64",
		Allocatable: cluster.Resources{CPUMillis: 4000, MemBytes: 8 << 30},
	})
	if code != http.StatusCreated {
		e.t.Fatalf("enroll: %d %v", code, out)
	}
	return e.client([]byte(out["certificate"].(string)), keyPEM)
}

// joinLive joins and sends a first heartbeat, as a started agent does: only
// nodes that report take new instances.
func (e *env) joinLive(name string) *http.Client {
	e.t.Helper()
	c := e.join(name)
	if code, out := e.do(c, "POST", "/api/v1/nodes/"+name+"/status", StatusReport{AgentVersion: version.Version, FreeDiskBytes: 50 << 30}); code != http.StatusOK {
		e.t.Fatalf("heartbeat %s: %d %v", name, code, out)
	}
	return c
}

func TestJoinReportAndList(t *testing.T) {
	e := newEnv(t)
	w1 := e.join("w1")

	code, out := e.do(w1, "POST", "/api/v1/nodes/w1/status", StatusReport{AgentVersion: version.Version, FreeDiskBytes: 50 << 30})
	if code != http.StatusOK || out["lastHeartbeat"] == nil {
		t.Fatalf("status: %d %v", code, out)
	}
	code, out = e.do(e.role("alice", ca.RoleOperator), "GET", "/api/v1/nodes", nil)
	items, _ := out["items"].([]any)
	if code != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["name"] != "w1" {
		t.Fatalf("list: %d %v", code, out)
	}
	code, out = e.do(e.role("alice", ca.RoleOperator), "POST", "/api/v1/nodes/w1/cordon", nil)
	if code != http.StatusOK || out["cordoned"] != true {
		t.Errorf("cordon: %d %v", code, out)
	}
}

func TestAuthorization(t *testing.T) {
	e := newEnv(t)
	w1 := e.join("w1")
	e.join("w2")
	anon := e.client(nil, nil)
	mon := e.role("prometheus", ca.RoleMonitoring)

	cases := []struct {
		name   string
		c      *http.Client
		method string
		path   string
		body   any
		status int
		code   string
	}{
		{"anonymous list", anon, "GET", "/api/v1/nodes", nil, 401, CodeUnauthenticated},
		{"anonymous metrics", anon, "GET", "/metrics", nil, 401, CodeUnauthenticated},
		{"worker lists nodes", w1, "GET", "/api/v1/nodes", nil, 403, CodeForbidden},
		{"worker cordons", w1, "POST", "/api/v1/nodes/w2/cordon", nil, 403, CodeForbidden},
		{"worker issues token", w1, "POST", "/api/v1/enrollment-tokens", TokenRequest{}, 403, CodeForbidden},
		{"worker reports for another node", w1, "POST", "/api/v1/nodes/w2/status", StatusReport{AgentVersion: version.Version}, 403, CodeForbidden},
		{"monitoring lists nodes", mon, "GET", "/api/v1/nodes", nil, 403, CodeForbidden},
		{"operator reports status", e.role("alice", ca.RoleOperator), "POST", "/api/v1/nodes/w1/status", StatusReport{}, 403, CodeForbidden},
		{"unknown node", e.role("alice", ca.RoleOperator), "GET", "/api/v1/nodes/ghost", nil, 404, CodeNotFound},
		{"unknown operation", e.role("alice", ca.RoleOperator), "GET", "/api/v1/operations/op-x", nil, 404, CodeNotFound},
	}
	for _, c := range cases {
		status, out := e.do(c.c, c.method, c.path, c.body)
		if status != c.status || errCode(out) != c.code {
			t.Errorf("%s: %d %q, want %d %q", c.name, status, errCode(out), c.status, c.code)
		}
	}
	for _, path := range []string{"/metrics", "/api/v1/metrics/targets"} {
		req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
		res, err := mon.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Errorf("monitoring scrape %s: %v %v", path, err, res)
		} else {
			res.Body.Close()
		}
	}
}

func TestForeignCertificateRejected(t *testing.T) {
	e := newEnv(t)
	other, _ := ca.Generate("other-ca")
	c, k, _ := other.IssueClient("alice", ca.RoleOperator)
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/nodes", nil)
	if res, err := e.client(c, k).Do(req); err == nil {
		res.Body.Close()
		if res.StatusCode == 200 {
			t.Fatal("certificate from another CA accepted")
		}
	}
	// A cluster certificate that is not a role-bearing client certificate is
	// refused (here at the handshake: server-only key usage).
	c, k, _ = e.m.CA.IssueServer("api2", []string{"x"}, nil)
	req, _ = http.NewRequest("GET", e.srv.URL+"/api/v1/nodes", nil)
	if res, err := e.client(c, k).Do(req); err == nil {
		res.Body.Close()
		if res.StatusCode == 200 {
			t.Error("server certificate accepted as a client identity")
		}
	}
}

func TestEnrollmentRefusals(t *testing.T) {
	e := newEnv(t)
	anon := e.client(nil, nil)
	_, csr, _ := worker.GenerateCSR("w1")
	status, out := e.do(anon, "POST", "/api/v1/enroll", EnrollRequest{Token: "kt_bad.bad", Name: "w1", CSR: string(csr), AgentVersion: version.Version})
	if status != 403 || strings.Contains(out["error"].(map[string]any)["message"].(string), "not found") {
		t.Errorf("bad token: %d %v (must not reveal why)", status, out)
	}
	status, out = e.do(anon, "POST", "/api/v1/enroll", map[string]any{"token": "x", "extra": 1})
	if status != 400 || errCode(out) != CodeInvalid {
		t.Errorf("unknown field: %d %v", status, out)
	}
	big := strings.Repeat("a", maxBody+10)
	status, _ = e.do(anon, "POST", "/api/v1/enroll", EnrollRequest{Token: big, Name: "w1", CSR: string(csr)})
	if status != 400 {
		t.Errorf("oversized body: %d", status)
	}
	// Incompatible version is actionable and reported as such.
	op := e.role("alice", ca.RoleOperator)
	_, tok := e.do(op, "POST", "/api/v1/enrollment-tokens", TokenRequest{})
	status, out = e.do(anon, "POST", "/api/v1/enroll", EnrollRequest{Token: tok["token"].(string), Name: "w1", CSR: string(csr), AgentVersion: "99.0.0"})
	if status != 409 || errCode(out) != CodeIncompatible {
		t.Errorf("incompatible: %d %v", status, out)
	}
	status, out = e.do(op, "POST", "/api/v1/enrollment-tokens", TokenRequest{TTL: "48h"})
	if status != 400 {
		t.Errorf("ttl over 24h: %d %v", status, out)
	}
}

func TestFencedWorkerAndVersionDrift(t *testing.T) {
	e := newEnv(t)
	w1 := e.join("w1")
	if status, out := e.do(w1, "POST", "/api/v1/nodes/w1/status", StatusReport{AgentVersion: "99.0.0"}); status != 409 || errCode(out) != CodeIncompatible {
		t.Errorf("drifted version: %d %v", status, out)
	}
	if n, _ := e.m.Nodes.Get("w1"); !n.Cordoned {
		t.Error("incompatible worker not cordoned")
	}
	if _, err := e.m.Nodes.Fence("w1", nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if status, _ := e.do(w1, "POST", "/api/v1/nodes/w1/status", StatusReport{AgentVersion: version.Version}); status != 403 {
		t.Errorf("fenced worker reported: %d", status)
	}
	_, csr, _ := worker.GenerateCSR("w1")
	if status, out := e.do(w1, "POST", "/api/v1/renew", RenewRequest{CSR: string(csr)}); status != 403 {
		t.Errorf("fenced worker renewed: %d %v", status, out)
	}
}

func TestRenewOverAPI(t *testing.T) {
	e := newEnv(t)
	w1 := e.join("w1")
	key, csr, _ := worker.GenerateCSR("w1")
	status, out := e.do(w1, "POST", "/api/v1/renew", RenewRequest{CSR: string(csr)})
	if status != 200 {
		t.Fatalf("renew: %d %v", status, out)
	}
	renewed := e.client([]byte(out["certificate"].(string)), key)
	if status, _ := e.do(renewed, "POST", "/api/v1/nodes/w1/status", StatusReport{AgentVersion: version.Version}); status != 200 {
		t.Errorf("renewed identity rejected: %d", status)
	}
	// A CSR for another node is refused even with a valid identity.
	_, other, _ := worker.GenerateCSR("w2")
	if status, _ := e.do(w1, "POST", "/api/v1/renew", RenewRequest{CSR: string(other)}); status != 403 {
		t.Errorf("renewal for another name: %d", status)
	}
}

func TestStatePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	m, _ := master.Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err := m.Nodes.Register(cluster.Node{Name: "w1", AgentVersion: version.Version}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Nodes.Cordon("w1"); err != nil {
		t.Fatal(err)
	}
	if _, err := master.Bootstrap(dir); err == nil {
		t.Fatal("a second master opened the same state")
	}
	m.Close()
	m2, err := master.Bootstrap(dir)
	t.Cleanup(func() { m2.Close() })
	if err != nil {
		t.Fatal(err)
	}
	n, err := m2.Nodes.Get("w1")
	if err != nil || !n.Cordoned {
		t.Errorf("after restart: %+v %v", n, err)
	}
}
