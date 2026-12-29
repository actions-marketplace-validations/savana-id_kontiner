package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/worker"
)

// routeRoles is every API route and the roles that may call it. A new route
// must be added here. "anyone" needs no certificate.
var routeRoles = map[string]string{
	"POST /api/v1/enroll": "anyone",

	"POST /api/v1/renew":                                     "worker",
	"POST /api/v1/nodes/{name}/status":                       "worker",
	"GET /api/v1/nodes/{name}/assignments":                   "worker",
	"GET /api/v1/nodes/{name}/changes":                       "worker",
	"POST /api/v1/nodes/{name}/instances":                    "worker",
	"POST /api/v1/nodes/{name}/volume-state":                 "worker",
	"POST /api/v1/nodes/{name}/instance-material/{instance}": "worker",
	"GET /api/v1/nodes/{name}/log-requests":                  "worker",
	"POST /api/v1/nodes/{name}/log-replies":                  "worker",
	"POST /api/v1/nodes/{name}/exec-sessions/{id}":           "worker",
	"POST /api/v1/nodes/{name}/moves":                        "worker",
	"POST /api/v1/nodes/{name}/moves/{op}/{volume}/data":     "worker",
	"GET /api/v1/nodes/{name}/moves/{op}/{volume}/data":      "worker",
	"GET /api/v1/ingress/config":                             "worker",
	"POST /api/v1/ingress/ack":                               "worker",

	"GET /api/v1/nodes":                   "operator",
	"GET /api/v1/nodes/{name}":            "operator",
	"POST /api/v1/nodes/{name}/cordon":    "operator",
	"POST /api/v1/nodes/{name}/uncordon":  "operator",
	"POST /api/v1/nodes/{name}/drain":     "operator",
	"GET /api/v1/nodes/{name}/drain":      "operator",
	"POST /api/v1/nodes/{name}/fence":     "operator",
	"POST /api/v1/nodes/{name}/unfence":   "operator",
	"GET /api/v1/restore-hold":            "operator",
	"POST /api/v1/restore-hold/release":   "operator",
	"POST /api/v1/enrollment-tokens":      "operator",
	"POST /api/v1/monitoring/credentials": "operator",
	"POST /api/v1/ingress/credentials":    "operator",
	"POST /api/v1/portal/identity":        "operator",
	"POST /api/v1/volumes":                "operator",
	"GET /api/v1/instances/{id}/targets":  "operator",
	"POST /api/v1/instances/{id}/migrate": "operator",
	"GET /api/v1/migrations/{id}":         "operator",
	"DELETE /api/v1/boxes/{name}":         "operator",
	"POST /api/v1/boxes/{name}/delete":    "operator",
	"POST /api/v1/exec":                   "operator",
	"POST /api/v1/exec/session":           "operator",
	"GET /api/v1/port-forward":            "operator",
	"PUT /api/v1/kinds/{kind}":            "operator",
	"DELETE /api/v1/kinds/{kind}":         "operator",
	"PUT /api/v1/plugins/{name}":          "operator",
	"DELETE /api/v1/plugins/{name}":       "operator",

	"GET /api/v1/nodes/{name}/drain/preview":             "operator",
	"POST /api/v1/nodes/{name}/drain/versions/{version}": "operator",

	"POST /api/v1/apply":                                              "operator deployer",
	"GET /api/v1/boxes":                                               "operator deployer",
	"GET /api/v1/boxes/{name}/manifest":                               "operator deployer",
	"GET /api/v1/boxes/{name}":                                        "operator deployer",
	"GET /api/v1/boxes/{name}/revisions":                              "operator deployer",
	"GET /api/v1/boxes/{name}/revisions/{revision}":                   "operator deployer",
	"POST /api/v1/boxes/{name}/rollback":                              "operator deployer",
	"PATCH /api/v1/boxes/{name}/workloads/{workload}":                 "operator deployer",
	"POST /api/v1/boxes/{name}/workloads/{workload}/restart":          "operator deployer",
	"GET /api/v1/boxes/{name}/secrets":                                "operator deployer",
	"DELETE /api/v1/boxes/{name}/secrets/{secret}":                    "operator deployer",
	"GET /api/v1/boxes/{name}/configs/{config}":                       "operator deployer",
	"DELETE /api/v1/boxes/{name}/configs/{config}":                    "operator deployer",
	"DELETE /api/v1/boxes/{name}/configs/{config}/versions/{version}": "operator deployer",
	"DELETE /api/v1/instances/{id}":                                   "operator deployer",
	"GET /api/v1/operations":                                          "operator deployer",
	"GET /api/v1/operations/{id}":                                     "operator deployer",
	"GET /api/v1/operations/{id}/result":                              "operator deployer",
	"POST /api/v1/operations/{id}/abort":                              "operator deployer",
	"GET /api/v1/logs":                                                "operator deployer",
	"GET /api/v1/configs":                                             "operator deployer",
	"GET /api/v1/secrets":                                             "operator deployer",
	"GET /api/v1/external-secrets":                                    "operator deployer",
	"GET /api/v1/workloads":                                           "operator deployer",
	"GET /api/v1/services":                                            "operator deployer",
	"GET /api/v1/ingresses":                                           "operator deployer",
	"GET /api/v1/volumes":                                             "operator deployer",
	"GET /api/v1/cronjobs":                                            "operator deployer",
	"GET /api/v1/instances":                                           "operator deployer",
	"GET /api/v1/plugins":                                             "operator deployer",
	"GET /api/v1/plugins/{name}":                                      "operator deployer",

	// A box identity is limited further to what its plugin may use.
	"PUT /api/v1/boxes/{name}/secrets/{secret}":            "operator deployer box",
	"PUT /api/v1/boxes/{name}/configs/{config}":            "operator deployer box",
	"GET /api/v1/kinds":                                    "operator deployer box",
	"GET /api/v1/kinds/{kind}":                             "operator deployer box",
	"GET /api/v1/kinds/{kind}/objects":                     "operator deployer box",
	"GET /api/v1/boxes/{name}/secret-bindings":             "operator box",
	"GET /api/v1/boxes/{name}/config-bindings":             "operator box",
	"PUT /api/v1/kinds/{kind}/objects/{box}/{name}/status": "operator box",

	"GET /api/v1/ingress/traefik": "operator ingress",
	"GET /metrics":                "operator monitoring",
	"GET /api/v1/metrics/targets": "operator monitoring",
}

// roleNames are the roles as routeRoles names them.
var roleNames = map[string]string{"operator": ca.RoleOperator, "deployer": ca.RoleDeployer, "worker": ca.RoleWorker,
	"box": ca.RoleBox, "monitoring": ca.RoleMonitoring, "ingress": ca.RoleIngress}

var pathParam = regexp.MustCompile(`\{[a-z]+\}`)

// routeCaller calls routes without a network, as a caller with a
// certificate (nil: none).
type routeCaller struct {
	t   *testing.T
	m   *master.Master
	mux *router
	h   http.Handler // what the private listener serves
}

func newRouteCaller(t *testing.T) *routeCaller {
	t.Helper()
	m, err := master.Bootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	mux, err := (&Server{M: m}).routes()
	if err != nil {
		t.Fatal(err)
	}
	return &routeCaller{t: t, m: m, mux: mux, h: audited("private", mux, auditPrivate)}
}

func (c *routeCaller) cert(role string, boxes ...string) *x509.Certificate {
	c.t.Helper()
	var certPEM []byte
	var err error
	if role == ca.RoleBox {
		_, csr, cerr := worker.GenerateCSR("x")
		if cerr != nil {
			c.t.Fatal(cerr)
		}
		certPEM, err = c.m.CA.SignBoxCSR(csr, "plugin", "instance", "0")
	} else {
		certPEM, _, err = c.m.CA.IssueClientFor("caller", role, ca.MaxClientValidity, boxes...)
	}
	if err != nil {
		c.t.Fatal(err)
	}
	b, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		c.t.Fatal(err)
	}
	return cert
}

// call sends an empty JSON object to pattern, with "ghost" for every path
// parameter, and returns the status and the error message.
func (c *routeCaller) call(pattern string, cert *x509.Certificate) (int, string) {
	c.t.Helper()
	method, path, _ := strings.Cut(pathParam.ReplaceAllString(pattern, "ghost"), " ")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // long polls return at once
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader("{}"))
	r.TLS = &tls.ConnectionState{}
	if cert != nil {
		r.TLS.VerifiedChains = [][]*x509.Certificate{{cert, c.m.CA.Cert}}
	}
	if _, got := c.mux.Handler(r); got != pattern {
		c.t.Fatalf("%s %s is served by %q, want %q", method, path, got, pattern)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	var body errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body.Error.Message
}

func TestEveryRouteWithEveryRole(t *testing.T) {
	c := newRouteCaller(t)
	for _, p := range c.mux.patterns {
		if _, ok := routeRoles[p]; !ok {
			t.Errorf("route %q is not in routeRoles: add it with the roles that may call it", p)
		}
	}
	for p := range routeRoles {
		if !slices.Contains(c.mux.patterns, p) {
			t.Errorf("routeRoles has %q, which is not a route", p)
		}
	}
	if t.Failed() {
		return
	}
	certs := map[string]*x509.Certificate{"no certificate": nil}
	for name, role := range roleNames {
		certs[name] = c.cert(role)
	}
	for pattern, roles := range routeRoles {
		for role, cert := range certs {
			status, msg := c.call(pattern, cert)
			refused := status == http.StatusUnauthorized || strings.HasSuffix(msg, "may not call this endpoint")
			allowed := roles == "anyone" || slices.Contains(strings.Fields(roles), role)
			if refused == allowed {
				t.Errorf("%s as %s: %d %q, want allowed %v", pattern, role, status, msg, allowed)
			}
			if !allowed && (cert == nil) != (status == http.StatusUnauthorized) {
				t.Errorf("%s as %s: refused with %d", pattern, role, status)
			}
		}
	}
}

// A deployer limited to one Box is refused for another Box on every route
// that names a Box in its path.
func TestEveryBoxRouteKeepsToTheDeployersBoxes(t *testing.T) {
	c := newRouteCaller(t)
	scoped := c.cert(ca.RoleDeployer, "other")
	checked := 0
	for pattern, roles := range routeRoles {
		if !strings.Contains(pattern, "/boxes/{name}") || !strings.Contains(roles, "deployer") {
			continue
		}
		checked++
		if status, msg := c.call(pattern, scoped); status != http.StatusForbidden || !strings.Contains(msg, "may only use Box(es) other") {
			t.Errorf("%s: %d %q, want 403 for a deployer of another Box", pattern, status, msg)
		}
	}
	if checked < 9 {
		t.Errorf("only %d routes checked", checked)
	}
}
