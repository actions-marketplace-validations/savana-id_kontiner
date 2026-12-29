package api

import (
	"bytes"
	"encoding/base64"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

// logBuffer collects the process's log during a test.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// take returns what was logged since the last call.
func (l *logBuffer) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.b.String()
	l.b.Reset()
	return s
}

func captureLog(t *testing.T) *logBuffer {
	l := &logBuffer{}
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return l
}

// Every route that is not a read leaves one line for every role, refused or
// not, except the routine reports. Reads leave none.
func TestEveryChangeIsAudited(t *testing.T) {
	c := newRouteCaller(t)
	logged := captureLog(t)
	for p := range routineReports {
		if _, ok := routeRoles[p]; !ok {
			t.Errorf("routineReports has %q, which is not a route", p)
		}
	}
	for name, role := range roleNames {
		cert := c.cert(role)
		for pattern := range routeRoles {
			logged.take()
			c.call(pattern, cert)
			want := 1
			if strings.HasPrefix(pattern, "GET ") || routineReports[pattern] == role {
				want = 0
			}
			got := logged.take()
			if n := strings.Count(got, "audit: private "); n != want {
				t.Errorf("%s as %s: %d audit lines, want %d: %s", pattern, name, n, want, got)
			}
			if want == 1 && !strings.Contains(got, " by "+cert.Subject.CommonName+" ("+role+", serial "+cert.SerialNumber.Text(16)+") from ") {
				t.Errorf("%s as %s: the caller is missing: %s", pattern, name, got)
			}
		}
	}
	// Without a certificate, a refused change is logged as well.
	c.call("DELETE /api/v1/boxes/{name}", nil)
	if got := logged.take(); !strings.Contains(got, "audit: private DELETE /api/v1/boxes/ghost -> 401 by unauthenticated from ") {
		t.Errorf("unauthenticated: %s", got)
	}
}

// No secret value, token, key, or certificate reaches the log, also when the
// request is refused or malformed.
func TestAuditHasNoSecretValues(t *testing.T) {
	e := newEnv(t)
	operator := e.role("alice", ca.RoleOperator)
	if code, body := e.apply(operator, webManifest, "", ""); code != http.StatusAccepted {
		t.Fatalf("apply: %d %s", code, body)
	}
	logged := captureLog(t)
	const secret = "hunter2-Sup3r-Secret"
	hidden := []string{secret, base64.StdEncoding.EncodeToString([]byte(secret))}

	secretBody := sdk.SecretUpdate{Values: map[string][]byte{"password": []byte(secret)}}
	configBody := sdk.BoxConfigUpdate{Data: map[string]string{"dsn": "postgres://app:" + secret + "@db/app"}}
	for _, c := range []struct {
		method, path string
		body         any
		status       int
	}{
		{"PUT", "/api/v1/boxes/web/secrets/db", secretBody, 200},
		{"PUT", "/api/v1/boxes/web/configs/app", configBody, 200},
		{"PUT", "/api/v1/boxes/web/secrets/NOT_VALID", secretBody, 400},
		{"PUT", "/api/v1/boxes/web/secrets/db", map[string]string{"values": secret}, 400},
		{"PUT", "/api/v1/boxes/web/configs/app", map[string]string{secret: secret}, 400},
		{"DELETE", "/api/v1/boxes/web/secrets/db?reason=" + secret, nil, 204},
		{"DELETE", "/api/v1/boxes/web/configs/app", nil, 204},
		{"POST", "/api/v1/enrollment-tokens", TokenRequest{TTL: "10m"}, 201},
		{"POST", "/api/v1/monitoring/credentials", map[string]string{}, 201},
		{"POST", "/api/v1/ingress/credentials", map[string]string{}, 201},
		{"POST", "/api/v1/portal/identity", map[string]string{}, 200},
	} {
		logged.take()
		code, out := e.do(operator, c.method, c.path, c.body)
		if code != c.status {
			t.Errorf("%s %s: %d %v, want %d", c.method, c.path, code, out, c.status)
		}
		for _, key := range []string{"token", "key", "privateKey", "certificate"} {
			if v, _ := out[key].(string); v != "" {
				hidden = append(hidden, v)
			}
		}
		path, _, _ := strings.Cut(c.path, "?")
		got := logged.take()
		if want := "audit: private " + c.method + " " + path + " -> "; strings.Count(got, want) != 1 {
			t.Errorf("%s %s is not audited: %q", c.method, path, got)
		}
		for _, h := range hidden {
			if strings.Contains(got, h) {
				t.Errorf("%s %s: the log has a secret value: %s", c.method, path, got)
			}
		}
		if strings.Contains(got, "BEGIN ") {
			t.Errorf("%s %s: the log has PEM data: %s", c.method, path, got)
		}
	}
	if len(hidden) < 5 {
		t.Errorf("only %d values looked for: the token and issued credentials were not found in the answers", len(hidden))
	}

	// A failed enrollment does not log the token tried.
	logged.take()
	e.do(e.client(nil, nil), "POST", "/api/v1/enroll", EnrollRequest{Token: secret, Name: "w9", CSR: "x"})
	if got := logged.take(); strings.Contains(got, secret) || !strings.Contains(got, "/api/v1/enroll -> 403 by unauthenticated from 127.0.0.1") {
		t.Errorf("failed enrollment: %q", got)
	}
}

func TestAuditLineCannotBeForged(t *testing.T) {
	e := newEnv(t)
	logged := captureLog(t)
	e.do(e.role("ci", ca.RoleDeployer), "DELETE", "/api/v1/boxes/x%0Aaudit:%20forged", nil)
	if got := logged.take(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "x%0Aaudit:%20forged -> 403 by ci") {
		t.Errorf("log: %q", got)
	}
}

// A change through the public listener is logged once, as public.
func TestPublicChangeIsAuditedOnce(t *testing.T) {
	p := newPublicEnv(t)
	logged := captureLog(t)
	c, k := p.identity("alice", ca.RoleOperator, ca.MaxClientValidity/24)
	if code, _, err := p.call(p.client(c, k), "POST", "/api/v1/apply"); err != nil || code != http.StatusBadRequest {
		t.Fatalf("apply: %d %v", code, err)
	}
	if got := logged.take(); strings.Count(got, "audit:") != 1 || !strings.Contains(got, "audit: public POST /api/v1/apply -> 400 by alice") {
		t.Errorf("log: %q", got)
	}
}

// Exec sessions outlive the server's timeouts, so their handlers must reach
// the connection through the audit wrapper.
func TestAuditKeepsConnectionControls(t *testing.T) {
	errs := make(chan error, 4)
	h := audited("private", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		errs <- rc.EnableFullDuplex()
		errs <- rc.SetReadDeadline(time.Time{})
		errs <- rc.SetWriteDeadline(time.Time{})
		errs <- rc.Flush()
	}), auditPrivate)
	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	for range 4 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}
