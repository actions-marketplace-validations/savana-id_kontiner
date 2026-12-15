package api

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
)

func TestMonitoringCredentials(t *testing.T) {
	e := newEnv(t)
	code, out := e.do(e.role("alice", ca.RoleOperator), "POST", "/api/v1/monitoring/credentials", nil)
	if code != http.StatusCreated {
		t.Fatalf("operator: %d %v", code, out)
	}
	b, _ := pem.Decode([]byte(out["certificate"].(string)))
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil || ca.RoleOf(cert) != ca.RoleMonitoring || time.Until(cert.NotAfter) < 300*24*time.Hour {
		t.Fatalf("issued %v (%v)", cert, err)
	}
	// The identity may scrape metrics.
	mon := e.client([]byte(out["certificate"].(string)), []byte(out["key"].(string)))
	if code, _ := e.do(mon, "GET", "/metrics", nil); code != http.StatusOK {
		t.Errorf("monitoring scrape: %d", code)
	}
	cert2, key2, _ := e.m.CA.IssueClientFor("ci", ca.RoleDeployer, time.Hour)
	for name, c := range map[string]*http.Client{"deployer": e.client(cert2, key2), "monitoring": mon, "worker": e.join("w1")} {
		if code, _ := e.do(c, "POST", "/api/v1/monitoring/credentials", nil); code != http.StatusForbidden {
			t.Errorf("%s got credentials: %d", name, code)
		}
	}
}

// The monitoring Box is a system Box: even a deployer allowed every Box can
// neither see nor change it; operators can.
func TestSystemBoxOperatorsOnly(t *testing.T) {
	e := newEnv(t)
	e.joinLive("w1")
	op := e.role("alice", ca.RoleOperator)
	doc := strings.ReplaceAll(strings.Replace(webManifest, "IMAGE", "1", 1), "name: web}\nspec: {members", "name: monitoring}\nspec: {members")
	cert, key, _ := e.m.CA.IssueClientFor("ci", ca.RoleDeployer, time.Hour) // no scope: every Box
	ci := e.client(cert, key)

	if code, body := e.apply(ci, doc, "", ""); code != http.StatusForbidden || !strings.Contains(string(body), "system Box") {
		t.Fatalf("deployer applied the system Box: %d %s", code, body)
	}
	if code, body := e.apply(op, doc, "", ""); code != http.StatusAccepted {
		t.Fatalf("operator apply: %d %s", code, body)
	}
	e.m.Reconcile(time.Now())
	for _, path := range []string{"/api/v1/boxes/monitoring", "/api/v1/logs?box=monitoring"} {
		if code, _ := e.do(ci, "GET", path, nil); code != http.StatusForbidden && code != http.StatusNotFound {
			t.Errorf("deployer GET %s: %d", path, code)
		}
	}
	if code, _ := e.do(ci, "POST", "/api/v1/boxes/monitoring/rollback", RollbackRequest{}); code != http.StatusForbidden {
		t.Errorf("deployer rollback: %d", code)
	}
	for _, path := range []string{"/api/v1/boxes", "/api/v1/workloads", "/api/v1/instances", "/api/v1/operations"} {
		_, out := e.do(ci, "GET", path, nil)
		if items, _ := out["items"].([]any); len(items) != 0 {
			t.Errorf("deployer sees %s: %v", path, items)
		}
		_, out = e.do(op, "GET", path, nil)
		if items, _ := out["items"].([]any); len(items) == 0 {
			t.Errorf("operator does not see %s", path)
		}
	}
	if code, _ := e.do(op, "GET", "/api/v1/boxes/monitoring", nil); code != http.StatusOK {
		t.Errorf("operator get: %d", code)
	}
}
