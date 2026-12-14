package cli

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
)

const cliManifest = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: web}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
`

type cliEnv struct {
	m     *master.Master
	url   string
	dir   string
	creds string
}

// startAPI runs a real API server and writes an operator identity to disk.
func startAPI(t *testing.T) *cliEnv {
	t.Helper()
	m, err := master.Bootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cert, key, _ := m.CA.IssueServer("api", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	cfg, _ := api.TLSConfig(m.CA, cert, key)
	h, _ := (&api.Server{M: m}).Handler()
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	creds := filepath.Join(dir, "ci")
	c, k, _ := m.CA.IssueClient("ci", ca.RoleOperator)
	os.MkdirAll(creds, 0o700)
	os.WriteFile(filepath.Join(creds, "client.crt"), c, 0o644)
	os.WriteFile(filepath.Join(creds, "client.key"), k, 0o600)
	os.WriteFile(filepath.Join(creds, "ca.crt"), m.CA.CertPEM(), 0o644)
	os.WriteFile(filepath.Join(dir, "web.yaml"), []byte(cliManifest), 0o644)
	t.Setenv("KONTINER_CONFIG", filepath.Join(dir, "config.json"))
	return &cliEnv{m: m, url: srv.URL, dir: dir, creds: creds}
}

func run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestApplyWaitContract(t *testing.T) {
	e := startAPI(t)
	defer func(p time.Duration) { pollInterval = p }(pollInterval)
	pollInterval = 10 * time.Millisecond
	file := filepath.Join(e.dir, "web.yaml")

	// No server configured: unreachable, nothing applied.
	if code, _, stderr := run("apply", "-f", file); code != deploy.ExitUnreachable || !strings.Contains(stderr, "context add") {
		t.Fatalf("no server: %d %s", code, stderr)
	}
	if code, out, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatalf("context add: %d %s %s", code, out, stderr)
	}
	if raw, _ := os.ReadFile(filepath.Join(e.dir, "config.json")); !strings.Contains(string(raw), `"current": "lab"`) {
		t.Errorf("config: %s", raw)
	}
	if fi, _ := os.Stat(filepath.Join(e.dir, "config.json")); fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode %v", fi.Mode())
	}
	// Invalid locally: exit 2, no request needed.
	bad := filepath.Join(e.dir, "bad.yaml")
	os.WriteFile(bad, []byte(strings.Replace(cliManifest, "replicas", "replica", 1)), 0o644)
	if code, _, stderr := run("apply", "-f", bad); code != deploy.ExitInvalid || !strings.Contains(stderr, "replica") {
		t.Errorf("invalid: %d %s", code, stderr)
	}
	if code, out, _ := run("apply", "-f", file, "--dry-run"); code != 0 || !strings.Contains(out, "nothing applied") {
		t.Errorf("dry run: %d %s", code, out)
	}

	// Timeout: exit 3, Result printed, operation still running.
	code, out, stderr := run("apply", "-f", file, "--wait", "--timeout", "50ms", "--output", "json")
	res, err := deploy.Parse([]byte(out))
	if code != deploy.ExitTimeout || err != nil || res.Phase != "Pending" || !strings.Contains(stderr, "kontiner operation wait "+res.OperationID) {
		t.Fatalf("timeout: %d %q %q %v", code, out, stderr, err)
	}
	// Busy Box: exit 5.
	if code, _, stderr := run("apply", "-f", file); code != deploy.ExitConflict {
		t.Errorf("busy: %d %s", code, stderr)
	}

	// A controller finishes the operation while the CLI waits.
	go func() {
		time.Sleep(50 * time.Millisecond)
		e.m.Operations.Advance(res.OperationID, operation.Running, "")
		time.Sleep(50 * time.Millisecond)
		e.m.Operations.Advance(res.OperationID, operation.Succeeded, "")
	}()
	code, out, stderr = run("operation", "wait", res.OperationID, "--output", "json", "--timeout", "10s")
	final, err := deploy.Parse([]byte(out))
	if code != deploy.ExitSucceeded || err != nil || final.Phase != "Succeeded" || final.Revision != 1 {
		t.Fatalf("wait: %d %q %q", code, out, stderr)
	}

	// A failed operation exits 1 with the result.
	code, out, _ = run("apply", "-f", file, "--output", "json")
	var r2 deploy.Result
	json.Unmarshal([]byte(out), &r2)
	e.m.Operations.Advance(r2.OperationID, operation.Failed, "image pull failed")
	code, out, _ = run("operation", "wait", r2.OperationID)
	if code != deploy.ExitFailed || !strings.Contains(out, "image pull failed") {
		t.Errorf("failed: %d %s", code, out)
	}

	// Explicit flags override the context; a non-operator identity is refused (4).
	mon := filepath.Join(e.dir, "mon")
	c, k, _ := e.m.CA.IssueClient("prom", ca.RoleMonitoring)
	os.MkdirAll(mon, 0o700)
	os.WriteFile(filepath.Join(mon, "c.crt"), c, 0o644)
	os.WriteFile(filepath.Join(mon, "c.key"), k, 0o600)
	if code, _, stderr := run("get", "nodes", "--cert-file", filepath.Join(mon, "c.crt"), "--key-file", filepath.Join(mon, "c.key")); code != deploy.ExitUnreachable || !strings.Contains(stderr, "forbidden") {
		t.Errorf("monitoring get nodes: %d %s", code, stderr)
	}
	if code, out, _ := run("get", "nodes"); code != 0 || !strings.HasPrefix(out, "NAME") {
		t.Errorf("get nodes: %d %s", code, out)
	}
}

func TestApplyRejectsHTTP(t *testing.T) {
	e := startAPI(t)
	code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml"), "--server", "http://127.0.0.1:1",
		"--ca-file", filepath.Join(e.creds, "ca.crt"), "--cert-file", filepath.Join(e.creds, "client.crt"), "--key-file", filepath.Join(e.creds, "client.key"))
	if code != deploy.ExitUnreachable || !strings.Contains(stderr, "https://") {
		t.Errorf("http server: %d %s", code, stderr)
	}
}

func TestNodeStatus(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }
	cases := []struct {
		n          map[string]any
		status, hb string
	}{
		{map[string]any{"lastHeartbeat": ago(3 * time.Second)}, "Ready", "3s ago"},
		{map[string]any{}, "NotReady", "never"},
		{map[string]any{"lastHeartbeat": "0001-01-01T00:00:00Z"}, "NotReady", "never"},
		{map[string]any{"lastHeartbeat": ago(2 * time.Minute)}, "NotReady", "2m0s ago"},
		{map[string]any{"lastHeartbeat": ago(time.Second), "cordoned": true}, "cordoned", "1s ago"},
		{map[string]any{"lastHeartbeat": ago(time.Hour), "fenced": true}, "NotReady,fenced", "1h0m0s ago"},
	}
	for _, c := range cases {
		if s, hb := nodeStatus(c.n, now); s != c.status || hb != c.hb {
			t.Errorf("%v: %q %q, want %q %q", c.n, s, hb, c.status, c.hb)
		}
	}
}

func TestContextRemove(t *testing.T) {
	e := startAPI(t)
	for _, n := range []string{"lab", "prod"} {
		if code, _, stderr := run("context", "add", n, "--server", e.url, "--credentials", e.creds); code != 0 {
			t.Fatalf("add %s: %s", n, stderr)
		}
	}
	if code, _, _ := run("context", "remove", "prod"); code != 0 {
		t.Fatal("remove prod")
	}
	if _, out, _ := run("context", "list"); strings.Contains(out, "prod") || !strings.Contains(out, "* lab") {
		t.Errorf("after removing prod: %q", out)
	}
	if code, out, _ := run("context", "rm", "lab"); code != 0 || !strings.Contains(out, "removed the current context") {
		t.Errorf("remove current: %d %q", code, out)
	}
	if raw, _ := os.ReadFile(filepath.Join(e.dir, "config.json")); strings.Contains(string(raw), `"lab"`) {
		t.Errorf("config still has lab: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(e.creds, "client.key")); err != nil {
		t.Error("credentials deleted with the context")
	}
	if code, _, stderr := run("context", "remove", "nope"); code != 1 || !strings.Contains(stderr, "not found") {
		t.Errorf("unknown: %d %s", code, stderr)
	}
}

func TestGetBoxes(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	if code, _, stderr := run("get", "boxes"); code != 0 || !strings.Contains(stderr, "no boxes") {
		t.Errorf("empty: %d %s", code, stderr)
	}
	if code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatalf("apply: %s", stderr)
	}
	code, out, _ := run("get", "boxes")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 2 || !strings.HasPrefix(lines[0], "NAME") || !strings.HasPrefix(lines[1], "web ") {
		t.Errorf("table: %d %q", code, out)
	}
	code, out, _ = run("get", "boxes", "--output", "json")
	var items []map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &items) != nil || len(items) != 1 || items[0]["name"] != "web" {
		t.Errorf("json: %d %q", code, out)
	}
}

func TestDeleteBoxCLI(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	if code, _, stderr := run("delete", "box", "web"); code == 0 || !strings.Contains(stderr, "not found") {
		t.Errorf("unknown box: %d %s", code, stderr)
	}
	if code, out, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatalf("apply: %s %s", out, stderr)
	}
	// The apply cannot finish without workers: abort it, then delete.
	_, out, _ := run("get", "boxes", "--output", "json")
	var boxes []map[string]any
	json.Unmarshal([]byte(out), &boxes)
	if len(boxes) != 1 {
		t.Fatalf("boxes: %s", out)
	}
	run("operation", "abort", boxes[0]["lastOperation"].(string))
	for i := 0; i < 3; i++ {
		e.m.Reconcile(time.Now())
	}
	code, out, stderr := run("delete", "box", "web")
	if code != 0 || !strings.Contains(out, "box web: deleting (volumes are kept); operation") {
		t.Fatalf("delete: %d %q %s", code, out, stderr)
	}
	if _, out, _ := run("get", "boxes", "--output", "json"); strings.TrimSpace(out) != "[]" {
		t.Errorf("still listed: %s", out)
	}
	if code, _, stderr := run("delete", "box"); code != 2 || !strings.Contains(stderr, "Usage") {
		t.Errorf("usage: %d %s", code, stderr)
	}
}
