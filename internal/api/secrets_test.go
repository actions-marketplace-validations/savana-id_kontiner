package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/worker"
	"github.com/savana-id/kontiner/sdk"
)

func TestBoxSecretMaterialAndRevocation(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { _ = e.m.Close() })
	operator := e.role("alice", ca.RoleOperator)
	node := e.join("worker-one")
	other := e.join("worker-two")
	epoch := (&Server{M: e.m}).controlPlaneEpoch()
	if code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/status", StatusReport{AgentVersion: version.Version, ControlPlaneEpoch: epoch}); code != 200 {
		t.Fatalf("heartbeat: %d %v", code, out)
	}
	target := strings.Replace(webManifest, "  replicas: 2", "  replicas: 1\n  secrets: [{ref: notes-config, mountPath: /run/secrets/notes}]", 1)
	target = strings.Replace(target, "members: [{kind: Workload, name: web}]", "members: [{kind: Workload, name: web}, {kind: ExternalSecret, name: notes-config}]", 1)
	target = strings.Replace(target, "secrets: [{ref: notes-config, mountPath: /run/secrets/notes}]", "secretEnvFrom: [{ref: notes-config}]", 1)
	target += `---
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata: {name: notes-config}
spec: {vaultPath: database/primary}
`

	plugin := strings.ReplaceAll(webManifest, "name: web", "name: plugin-test")
	plugin = strings.Replace(plugin, "spec: {members: [{kind: Workload, name: plugin-test}]}", "spec: {members: [{kind: Workload, name: plugin-test}], apiAccess: {scope: 'secrets:write', boxes: [web]}}", 1)
	plugin = strings.Replace(plugin, "  replicas: 2", "  replicas: 1", 1)
	for _, doc := range []string{target, plugin} {
		if code, body := e.apply(operator, doc, "", ""); code != 202 {
			t.Fatalf("apply: %d %s", code, body)
		}
	}
	if err := e.m.Reconcile(time.Now()); err != nil {
		t.Fatal(err)
	}
	assignments, err := e.m.NodeAssignments("worker-one")
	if err != nil || len(assignments) != 2 {
		t.Fatalf("get assignments: %d, %v", len(assignments), err)
	}
	var pluginID, appID string
	var pluginGen, appGen uint64
	for _, a := range assignments {
		if a.Box == "plugin-test" {
			pluginID, pluginGen = a.InstanceID, a.PlacementGeneration
		} else {
			appID, appGen = a.InstanceID, a.PlacementGeneration
		}
	}
	key, csr, err := worker.GenerateCSR("spoofed-csr-name")
	if err != nil {
		t.Fatal(err)
	}
	request := InstanceMaterialRequest{PlacementGeneration: pluginGen, ControlPlaneEpoch: epoch, CSR: string(csr)}
	path := "/api/v1/nodes/worker-one/instance-material/" + pluginID
	code, out := e.do(node, "POST", path, request)
	if code != 200 {
		t.Fatalf("issue Box identity: %d %v", code, out)
	}
	pluginClient := e.client([]byte(out["certificate"].(string)), key)
	denied := []struct {
		client       *http.Client
		method, path string
		body         any
	}{
		{other, "POST", "/api/v1/nodes/worker-two/instance-material/" + pluginID, request},
		{node, "POST", "/api/v1/nodes/worker-one/instance-material/" + appID, InstanceMaterialRequest{PlacementGeneration: appGen + 1, ControlPlaneEpoch: epoch}},
		{pluginClient, "GET", "/api/v1/boxes/another/secret-bindings", nil},
		{pluginClient, "GET", "/api/v1/boxes/web", nil},
		{pluginClient, "PUT", "/api/v1/boxes/web/secrets/undeclared", sdk.SecretUpdate{Values: map[string][]byte{"key": []byte("x")}, Source: "source", SourceVersion: 1}},
	}
	for _, d := range denied {
		if code, _ := e.do(d.client, d.method, d.path, d.body); code != 403 {
			t.Errorf("%s %s: %d", d.method, d.path, code)
		}
	}
	if code, out := e.do(pluginClient, "GET", "/api/v1/boxes/web/secret-bindings", nil); code != 200 || !strings.Contains(testJSON(t, out), "database/primary") {
		t.Fatalf("list bindings: %d %v", code, out)
	}
	const sensitive = "integration-value-never-in-state"
	secretPath := "/api/v1/boxes/web/secrets/notes-config"
	update := sdk.SecretUpdate{Values: map[string][]byte{"password": []byte(sensitive)}, Source: "source", SourceVersion: 2}
	if code, out := e.do(pluginClient, "PUT", secretPath, update); code != 200 {
		t.Fatalf("sync Secret: %d %v", code, out)
	}
	update.Values["password"] = []byte("stale")
	update.SourceVersion = 1
	if code, out := e.do(pluginClient, "PUT", secretPath, update); code != 200 || out["sourceVersion"] != float64(2) {
		t.Fatalf("stale sync changed version: %d %v", code, out)
	}
	for _, path := range []string{"/api/v1/boxes/web", "/api/v1/boxes/web/secrets", "/api/v1/boxes/web/secret-bindings", "/api/v1/secrets", "/api/v1/external-secrets"} {
		code, out := e.do(operator, "GET", path, nil)
		if code != 200 || strings.Contains(testJSON(t, out), sensitive) || strings.Contains(testJSON(t, out), base64.StdEncoding.EncodeToString([]byte(sensitive))) {
			t.Fatalf("GET %s exposed value or failed: status %d", path, code)
		}
	}
	cert, key, err := e.m.CA.IssueClientFor("other-deployer", ca.RoleDeployer, time.Hour, "another")
	if err != nil {
		t.Fatal(err)
	}
	deployer := e.client(cert, key)
	for _, path := range []string{"/api/v1/secrets", "/api/v1/external-secrets"} {
		code, out := e.do(deployer, "GET", path, nil)
		items, ok := out["items"].([]any)
		if code != http.StatusOK || !ok || len(items) != 0 {
			t.Fatalf("out-of-scope metadata at %s: %d %v", path, code, out)
		}
	}
	item, err := e.m.KV.Get("secrets/web/notes-config")
	if err != nil || bytes.Contains(item.Value, []byte(sensitive)) || bytes.Contains(item.Value, []byte(base64.StdEncoding.EncodeToString([]byte(sensitive)))) {
		t.Fatal("Secret value is not encrypted in the store")
	}
	info, err := os.Stat(filepath.Join(e.m.DataDir, "master", "secrets.key"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("Secret key permissions: %v %v", info, err)
	}
	code, out = e.do(node, "POST", "/api/v1/nodes/worker-one/instance-material/"+appID, InstanceMaterialRequest{PlacementGeneration: appGen, ControlPlaneEpoch: epoch})
	if code != 200 || !strings.Contains(testJSON(t, out), base64.StdEncoding.EncodeToString([]byte(sensitive))) {
		t.Fatalf("worker did not receive assigned Secret: status %d", code)
	}

	// Change desired authorization while the existing certificate is still
	// in use. Authorization must check current Box state for every request.
	keyName := "boxes/plugin-test"
	box, err := e.m.KV.Get(keyName)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]json.RawMessage
	if err = json.Unmarshal(box.Value, &record); err != nil {
		t.Fatal(err)
	}
	var bundle map[string]json.RawMessage
	if err = json.Unmarshal(record["bundle"], &bundle); err != nil {
		t.Fatal(err)
	}
	delete(bundle, "apiAccess")
	b, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	record["bundle"] = b
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.m.KV.Put(keyName, raw, box.Revision); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.do(pluginClient, "GET", "/api/v1/boxes/web/secret-bindings", nil); code != 403 {
		t.Errorf("removed apiAccess still accepted: %d", code)
	}
}

func testJSON(t *testing.T, out any) string {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// imagePullSecrets reach the node assigned to run the image, and only it.
func TestImagePullSecretMaterial(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { _ = e.m.Close() })
	operator := e.role("alice", ca.RoleOperator)
	node := e.join("worker-one")
	other := e.join("worker-two")
	epoch := (&Server{M: e.m}).controlPlaneEpoch()
	if code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/status", StatusReport{AgentVersion: version.Version, ControlPlaneEpoch: epoch}); code != 200 {
		t.Fatalf("heartbeat: %d %v", code, out)
	}
	const token = "ghcr-pull-token-value"
	if code, out := e.do(operator, "PUT", "/api/v1/boxes/web/secrets/ghcr", sdk.SecretUpdate{Values: map[string][]byte{
		"registry": []byte("ghcr.io"), "username": []byte("bot"), "password": []byte(token)}}); code != 200 {
		t.Fatalf("set Secret: %d %v", code, out)
	}
	doc := strings.Replace(webManifest, "  replicas: 2", "  replicas: 1\n  imagePullSecrets: [{ref: ghcr}]", 1)
	if code, body := e.apply(operator, doc, "", ""); code != 202 {
		t.Fatalf("apply: %d %s", code, body)
	}
	if err := e.m.Reconcile(time.Now()); err != nil {
		t.Fatal(err)
	}
	as, err := e.m.NodeAssignments("worker-one")
	if err != nil || len(as) != 1 {
		t.Fatalf("assignments: %d %v", len(as), err)
	}
	a := as[0]
	if len(a.Spec.ImagePullSecrets) != 1 || a.Spec.SecretVersions != nil {
		t.Fatalf("spec: pull secrets %v, versions %v (a pull Secret must not roll the workload out)", a.Spec.ImagePullSecrets, a.Spec.SecretVersions)
	}
	req := InstanceMaterialRequest{PlacementGeneration: a.PlacementGeneration, ControlPlaneEpoch: epoch}
	code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/instance-material/"+a.InstanceID, req)
	if code != 200 || !strings.Contains(testJSON(t, out), base64.StdEncoding.EncodeToString([]byte(token))) {
		t.Fatalf("assigned node did not receive the pull Secret: %d", code)
	}
	if code, _ := e.do(other, "POST", "/api/v1/nodes/worker-two/instance-material/"+a.InstanceID, req); code != 403 {
		t.Errorf("another node got material: %d", code)
	}
}

// secretEnvFrom may name a Secret written with kt secret set (no
// ExternalSecret member): the assigned node receives it as material.
func TestSecretEnvFromBoxSecretMaterial(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { _ = e.m.Close() })
	operator := e.role("alice", ca.RoleOperator)
	node := e.join("worker-one")
	epoch := (&Server{M: e.m}).controlPlaneEpoch()
	if code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/status", StatusReport{AgentVersion: version.Version, ControlPlaneEpoch: epoch}); code != 200 {
		t.Fatalf("heartbeat: %d %v", code, out)
	}
	const value = "plain-box-secret-value"
	if code, out := e.do(operator, "PUT", "/api/v1/boxes/web/secrets/app-env", sdk.SecretUpdate{Values: map[string][]byte{"API_KEY": []byte(value)}}); code != 200 {
		t.Fatalf("set Secret: %d %v", code, out)
	}
	doc := strings.Replace(webManifest, "  replicas: 2", "  replicas: 1\n  secretEnvFrom: [{ref: app-env}]", 1)
	if code, body := e.apply(operator, doc, "", ""); code != 202 {
		t.Fatalf("apply: %d %s", code, body)
	}
	if err := e.m.Reconcile(time.Now()); err != nil {
		t.Fatal(err)
	}
	as, err := e.m.NodeAssignments("worker-one")
	if err != nil || len(as) != 1 {
		t.Fatalf("assignments: %d %v", len(as), err)
	}
	a := as[0]
	if a.Spec.SecretVersions["app-env"] == "" {
		t.Errorf("no Secret fingerprint: changing the Secret would not roll the workload out")
	}
	code, out := e.do(node, "POST", "/api/v1/nodes/worker-one/instance-material/"+a.InstanceID,
		InstanceMaterialRequest{PlacementGeneration: a.PlacementGeneration, ControlPlaneEpoch: epoch})
	if code != 200 || !strings.Contains(testJSON(t, out), base64.StdEncoding.EncodeToString([]byte(value))) {
		t.Fatalf("assigned node did not receive the Secret: %d", code)
	}
}
