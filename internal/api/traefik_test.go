package api

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/ca"
)

func TestIngressCredentialsAndTraefikConfig(t *testing.T) {
	e := newEnv(t)
	op := e.role("alice", ca.RoleOperator)
	code, out := e.do(op, "POST", "/api/v1/ingress/credentials", nil)
	if code != http.StatusCreated {
		t.Fatalf("operator: %d %v", code, out)
	}
	b, _ := pem.Decode([]byte(out["certificate"].(string)))
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil || ca.RoleOf(cert) != ca.RoleIngress {
		t.Fatalf("issued %v (%v)", cert, err)
	}
	ing := e.client([]byte(out["certificate"].(string)), []byte(out["key"].(string)))
	code, cfg := e.do(ing, "GET", "/api/v1/ingress/traefik", nil)
	if code != http.StatusOK || cfg["http"] == nil {
		t.Fatalf("ingress identity reads its config: %d %v", code, cfg)
	}
	// It may read nothing else, and nobody else gets an ingress identity
	// or the config (it carries TLS keys).
	for path, method := range map[string]string{"/api/v1/nodes": "GET", "/api/v1/boxes": "GET", "/metrics": "GET", "/api/v1/ingress/credentials": "POST"} {
		if code, _ := e.do(ing, method, path, nil); code != http.StatusForbidden {
			t.Errorf("ingress identity: %s %s = %d", method, path, code)
		}
	}
	mon := e.role("prom", ca.RoleMonitoring)
	for name, c := range map[string]*http.Client{"monitoring": mon, "worker": e.join("w1")} {
		if code, _ := e.do(c, "GET", "/api/v1/ingress/traefik", nil); code != http.StatusForbidden {
			t.Errorf("%s read the Traefik config: %d", name, code)
		}
		if code, _ := e.do(c, "POST", "/api/v1/ingress/credentials", nil); code != http.StatusForbidden {
			t.Errorf("%s got an ingress identity: %d", name, code)
		}
	}
}

func TestHostPortOnlyInIngressBox(t *testing.T) {
	e := newEnv(t)
	op := e.role("alice", ca.RoleOperator)
	doc := strings.Replace(strings.Replace(webManifest, "IMAGE", "1", 1), "[{kind: Workload, name: web}]", "[{kind: Workload, name: web}, {kind: Service, name: web}]", 1) +
		"---\napiVersion: kontiner.io/v1alpha1\nkind: Service\nmetadata: {name: web}\nspec: {workload: web, protocol: tcp, port: 8000, targetPort: 8000, type: HostPort, hostPort: 80}\n"
	code, body := e.apply(op, doc, "", "")
	if code != http.StatusBadRequest || !strings.Contains(string(body), "reserved for the ingress Box") {
		t.Errorf("HostPort outside the ingress Box: %d %s", code, body)
	}
	code, body = e.apply(op, strings.Replace(doc, "metadata: {name: web}\nspec: {members", "metadata: {name: traefik}\nspec: {members", 1), "", "?dryRun=true")
	if code != http.StatusOK {
		t.Errorf("HostPort in the ingress Box: %d %s", code, body)
	}
}
