package api

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/worker"
)

// pluginBox is a plugin Box with API access scope objects.
func pluginBox(name string) string {
	m := strings.ReplaceAll(webManifest, "name: web", "name: "+name)
	m = strings.Replace(m, "spec: {members: [{kind: Workload, name: "+name+"}]}",
		"spec: {members: [{kind: Workload, name: "+name+"}], apiAccess: {scope: objects}}", 1)
	return strings.Replace(m, "  replicas: 2", "  replicas: 1\n  scaling: {mode: manual}", 1)
}

const notesBackup = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: notes}
spec: {members: [{kind: Workload, name: web}, {kind: Backup, name: nightly}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
---
apiVersion: backup.example.io/v1
kind: Backup
metadata: {name: nightly}
spec: {volume: KEEP}
`

func TestPluginKindsAPI(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { _ = e.m.Close() })
	operator := e.role("alice", ca.RoleOperator)
	node := e.join("worker-one")
	epoch := (&Server{M: e.m}).controlPlaneEpoch()
	if code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/status", StatusReport{AgentVersion: version.Version, ControlPlaneEpoch: epoch}); code != 200 {
		t.Fatalf("heartbeat: %d %v", code, out)
	}

	// Before the kind exists, objects of it are refused (dry run too).
	doc := strings.Replace(notesBackup, "KEEP", "data", 1)
	if code, body := e.apply(operator, doc, "", "?dryRun=true"); code != 400 || !strings.Contains(string(body), "not registered") {
		t.Fatalf("unregistered: %d %s", code, body)
	}
	kind := KindRequest{Group: "backup.example.io", Version: "v1", Owner: "plugin-backup",
		Schema: []byte(`{"type": "object", "required": ["volume"], "properties": {"volume": {"type": "string", "pattern": "^[a-z]+$"}}}`)}
	if code, out := e.do(e.role("dana", ca.RoleDeployer), "PUT", "/api/v1/kinds/Backup", kind); code != 403 {
		t.Errorf("deployer registered a kind: %d %v", code, out)
	}
	if code, out := e.do(operator, "PUT", "/api/v1/kinds/Backup", kind); code != 200 {
		t.Fatalf("register: %d %v", code, out)
	}
	if code, body := e.apply(operator, strings.Replace(notesBackup, "KEEP", "Data!", 1), "", ""); code != 400 || !strings.Contains(string(body), "spec.volume: must match") {
		t.Fatalf("schema: %d %s", code, body)
	}
	for _, m := range []string{doc, pluginBox("plugin-backup"), pluginBox("plugin-other")} {
		if code, body := e.apply(operator, m, "", ""); code != 202 {
			t.Fatalf("apply: %d %s", code, body)
		}
	}
	if err := e.m.Reconcile(time.Now()); err != nil {
		t.Fatal(err)
	}
	identity := func(box string) *http.Client {
		assignments, err := e.m.NodeAssignments("worker-one")
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range assignments {
			if a.Box != box {
				continue
			}
			key, csr, err := worker.GenerateCSR("x")
			if err != nil {
				t.Fatal(err)
			}
			code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/instance-material/"+a.InstanceID,
				InstanceMaterialRequest{PlacementGeneration: a.PlacementGeneration, ControlPlaneEpoch: epoch, CSR: string(csr)})
			if code != 200 {
				t.Fatalf("identity %s: %d %v", box, code, out)
			}
			return e.client([]byte(out["certificate"].(string)), key)
		}
		t.Fatalf("no instance of %s", box)
		return nil
	}
	owner, stranger := identity("plugin-backup"), identity("plugin-other")

	code, out := e.do(owner, "GET", "/api/v1/kinds/Backup/objects", nil)
	items, _ := out["items"].([]any)
	if code != 200 || len(items) != 1 || !strings.Contains(testJSON(t, items[0]), `"volume":"data"`) {
		t.Fatalf("owner list: %d %v", code, out)
	}
	version := int64(out["version"].(float64))
	if code, _ := e.do(stranger, "GET", "/api/v1/kinds/Backup/objects", nil); code != 403 {
		t.Errorf("another plugin listed the objects: %d", code)
	}
	scoped, key, err := e.m.CA.IssueClientFor("other-deployer", ca.RoleDeployer, time.Hour, "another")
	if err != nil {
		t.Fatal(err)
	}
	if code, out := e.do(e.client(scoped, key), "GET", "/api/v1/kinds/Backup/objects", nil); code != 200 || len(out["items"].([]any)) != 0 {
		t.Errorf("out-of-scope deployer: %d %v", code, out)
	}

	// Status: the owner reports it; another plugin may not.
	st := StatusRequest{Status: []byte(`{"lastRun": "ok"}`), ObservedRevision: 1}
	if code, out := e.do(stranger, "PUT", "/api/v1/kinds/Backup/objects/notes/nightly/status", st); code != 403 {
		t.Errorf("stranger status: %d %v", code, out)
	}
	if code, out := e.do(owner, "PUT", "/api/v1/kinds/Backup/objects/notes/nightly/status", st); code != 204 {
		t.Fatalf("status: %d %v", code, out)
	}
	if code, out := e.do(owner, "PUT", "/api/v1/kinds/Backup/objects/notes/weekly/status", st); code != 404 {
		t.Errorf("status of a missing object: %d %v", code, out)
	}

	// A watch returns as soon as the objects change: here, another Box adds
	// one.
	type reply struct {
		code int
		body string
		err  error
	}
	done := make(chan reply, 1)
	start := time.Now()
	go func() {
		res, err := owner.Get(e.srv.URL + "/api/v1/kinds/Backup/objects?wait=8s&since=" + strconv.FormatInt(version, 10))
		if err != nil {
			done <- reply{err: err}
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		done <- reply{res.StatusCode, string(body), err}
	}()
	time.Sleep(100 * time.Millisecond)
	other := strings.ReplaceAll(strings.Replace(notesBackup, "KEEP", "logs", 1), "name: notes}", "name: wiki}")
	if code, body := e.apply(operator, other, "", ""); code != 202 {
		t.Fatalf("apply wiki: %d %s", code, body)
	}
	r := <-done
	if r.err != nil || r.code != 200 || !strings.Contains(r.body, `"changed":true`) || !strings.Contains(r.body, `"volume":"logs"`) || time.Since(start) > 5*time.Second {
		t.Fatalf("watch: %d %s %v after %s", r.code, r.body, r.err, time.Since(start))
	}
	if code, out := e.do(operator, "DELETE", "/api/v1/kinds/Backup", nil); code != 409 {
		t.Errorf("delete a kind in use: %d %v", code, out)
	}
}

// A plugin's per-Box agent gets an identity (the Box's other workloads do
// not) and sees and reports on its own Box's objects only.
func TestPluginAgentAPI(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { _ = e.m.Close() })
	operator := e.role("alice", ca.RoleOperator)
	node := e.join("worker-one")
	epoch := (&Server{M: e.m}).controlPlaneEpoch()
	if code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/status", StatusReport{AgentVersion: version.Version, ControlPlaneEpoch: epoch}); code != 200 {
		t.Fatalf("heartbeat: %d %v", code, out)
	}
	if code, out := e.do(operator, "PUT", "/api/v1/kinds/Backup", KindRequest{Group: "backup.example.io", Version: "v1", Owner: "plugin-backup"}); code != 200 {
		t.Fatalf("kind: %d %v", code, out)
	}
	agent := map[string]any{"image": "registry.lab.example/backup:1", "replicas": 1, "scaling": map[string]any{"mode": "manual"},
		"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}}}
	if code, out := e.do(operator, "PUT", "/api/v1/plugins/backup", map[string]any{"box": "plugin-backup", "version": "v0.1.0", "kinds": []string{"Backup"}, "agent": agent}); code != 200 {
		t.Fatalf("plugin: %d %v", code, out)
	}
	notes := strings.Replace(notesBackup, "KEEP", "data", 1)
	wiki := strings.ReplaceAll(notes, "name: notes}", "name: wiki}")
	for _, m := range []string{notes, wiki} {
		if code, body := e.apply(operator, m, "", ""); code != 202 {
			t.Fatalf("apply: %d %s", code, body)
		}
	}
	if err := e.m.Reconcile(time.Now()); err != nil {
		t.Fatal(err)
	}
	identity := func(box, workload string) (*http.Client, int) {
		assignments, err := e.m.NodeAssignments("worker-one")
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range assignments {
			if a.Box != box || a.Workload != workload {
				continue
			}
			key, csr, err := worker.GenerateCSR("x")
			if err != nil {
				t.Fatal(err)
			}
			code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/instance-material/"+a.InstanceID,
				InstanceMaterialRequest{PlacementGeneration: a.PlacementGeneration, ControlPlaneEpoch: epoch, CSR: string(csr)})
			if code != 200 {
				return nil, code
			}
			return e.client([]byte(out["certificate"].(string)), key), code
		}
		t.Fatalf("no instance of %s/%s", box, workload)
		return nil, 0
	}
	if _, code := identity("notes", "web"); code != 403 {
		t.Errorf("a user workload got an API identity: %d", code)
	}
	agentNotes, code := identity("notes", "backup-agent")
	if code != 200 {
		t.Fatalf("agent identity: %d", code)
	}
	code, out := e.do(agentNotes, "GET", "/api/v1/kinds/Backup/objects", nil)
	items, _ := out["items"].([]any)
	if code != 200 || len(items) != 1 || items[0].(map[string]any)["box"] != "notes" {
		t.Fatalf("agent list: %d %v", code, out)
	}
	st := StatusRequest{Status: []byte(`{"ok": true}`), ObservedRevision: 1}
	if code, _ := e.do(agentNotes, "PUT", "/api/v1/kinds/Backup/objects/notes/nightly/status", st); code != 204 {
		t.Errorf("own status: %d", code)
	}
	if code, _ := e.do(agentNotes, "PUT", "/api/v1/kinds/Backup/objects/wiki/nightly/status", st); code != 403 {
		t.Errorf("another Box's status: %d", code)
	}
	if code, _ := e.do(agentNotes, "PUT", "/api/v1/boxes/notes/secrets/x", map[string]any{"values": map[string]string{}}); code != 403 {
		t.Errorf("agent wrote a Secret: %d", code)
	}
	if code, out := e.do(operator, "GET", "/api/v1/plugins", nil); code != 200 || !strings.Contains(testJSON(t, out), `"backup"`) {
		t.Errorf("list plugins: %d %v", code, out)
	}
}
