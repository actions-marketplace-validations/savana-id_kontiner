package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
)

func TestSetupPluginRendersPinnedImage(t *testing.T) {
	root := filepath.Join("..", "..", "plugins", "external-secret-operator-vault")
	tmp := t.TempDir()
	b, err := os.ReadFile(filepath.Join(root, "descriptor.json"))
	if err != nil {
		t.Fatal(err)
	}
	var desc pluginDescriptor
	if err = json.Unmarshal(b, &desc); err != nil {
		t.Fatal(err)
	}
	desc.Image = "registry.example/operator@sha256:" + strings.Repeat("a", 64)
	b, err = json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(tmp, "descriptor.json")
	write := func(path string, b []byte) {
		t.Helper()
		if err = os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(path, b)
	source, err := os.ReadFile(filepath.Join(root, desc.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(tmp, desc.Manifest), source)
	args := []string{"setup", desc.Name, "--descriptor", path, "--box", "notes", "--vault-addr", "https://vault.example", "--api-url", "https://master.example", "--print"}
	var stdout, stderr bytes.Buffer
	if code := Run(args, &stdout, &stderr); code != 0 {
		t.Fatalf("setup: %d %s", code, stderr.String())
	}
	output := stdout.String()
	if strings.Contains(output, `"bindings"`) {
		t.Fatal("setup generated a legacy binding")
	}
	for _, want := range []string{desc.Image, "secrets:write", "https://vault.example", "https://master.example",
		`metadata: {name: "plugin-vault-notes"}`, `"role": "plugin-vault-notes"`} {
		if !strings.Contains(output, want) {
			t.Errorf("manifest does not contain %s", want)
		}
	}
	stdout.Reset()
	if code := Run(args, &stdout, &stderr); code != 0 || stdout.String() != output {
		t.Fatal("the same plugin config rendered differently")
	}
	e := startAPI(t)
	t.Cleanup(func() { _ = e.m.Close() })
	if code, _, errout := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(errout)
	}
	joinWorker(t, e, "w1")
	oldPoll := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = oldPoll })
	install := append(append([]string(nil), args[:len(args)-1]...), "--timeout", "25ms")
	assertRevision := func(want int64) {
		t.Helper()
		code, out, errout := run(install...)
		if code != deploy.ExitTimeout {
			t.Fatalf("setup: %d %s %s", code, out, errout)
		}
		boxes, err := e.m.ListBoxes()
		if err != nil || len(boxes) != 1 || boxes[0].Name != "plugin-vault-notes" {
			t.Fatalf("plugin Box not installed: %v %v", boxes, err)
		}
		rec, err := e.m.GetBox(boxes[0].Name)
		if err != nil || rec.Revision != want {
			t.Fatalf("plugin revision: %v %v", rec.Revision, err)
		}
		code, second, errout := run(install...)
		if code != deploy.ExitTimeout || strings.SplitN(out, "\n", 2)[0] != strings.SplitN(second, "\n", 2)[0] {
			t.Fatalf("repeated setup did not resume the same operation: %d %s %s", code, second, errout)
		}
		if err = e.m.Reconcile(time.Now()); err != nil {
			t.Fatal(err)
		}
		assigned, err := e.m.NodeAssignments("w1")
		if err != nil || len(assigned) == 0 {
			t.Fatalf("plugin assignment: %d %v", len(assigned), err)
		}
		for _, a := range assigned {
			if a.RevisionNum != want {
				continue
			}
			if !a.APIAccess {
				t.Fatal("plugin assignment has no API identity")
			}
			rejected, err := e.m.ReportInstances("w1", a.PlacedEpoch, []master.InstanceStatus{{InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration, FenceEpoch: a.PlacedEpoch, Phase: instance.PhaseReady, Ready: true}}, time.Now())
			if err != nil || len(rejected) != 0 {
				t.Fatalf("report plugin ready: %v %v", rejected, err)
			}
		}
		if err = e.m.Reconcile(time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	assertRevision(1)
	assertRevision(1)
	desc.Version = "v0.2.0"
	desc.Image = "registry.example/operator@sha256:" + strings.Repeat("b", 64)
	b, err = json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	write(path, b)
	assertRevision(2)
	legacyInstall := []string{"setup", desc.Name, "--descriptor", path, "--box", "older", "--vault-addr",
		"https://vault.example", "--api-url", "https://master.example", "--timeout", "25ms"}
	legacyArgs := append(append([]string(nil), legacyInstall...), "--legacy-name")
	if code, _, errout := run(legacyArgs...); code != deploy.ExitInvalid || !strings.Contains(errout, "omit --legacy-name") {
		t.Fatalf("fresh install accepted --legacy-name: %d %s", code, errout)
	}
	code, legacyManifest, errout := run(append(legacyArgs, "--print")...)
	if code != 0 {
		t.Fatalf("render legacy Box: %d %s", code, errout)
	}
	legacyFile := filepath.Join(tmp, "legacy.yaml")
	write(legacyFile, []byte(legacyManifest))
	if code, _, errout := run("apply", "-f", legacyFile); code != 0 {
		t.Fatalf("seed legacy Box: %d %s", code, errout)
	}
	if code, _, errout := run(legacyInstall...); code != deploy.ExitConflict || !strings.Contains(errout, "use --legacy-name") {
		t.Fatalf("setup failed to protect the existing identity: %d %s", code, errout)
	}
	if code, _, errout := run(legacyArgs...); code != deploy.ExitTimeout {
		t.Fatalf("setup did not resume the legacy operator: %d %s", code, errout)
	}
	if _, err := e.m.GetBox("plugin-vault-older"); err == nil {
		t.Fatal("setup created a second operator Box")
	}

	desc.Image = "registry.example/operator:latest"
	b, err = json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	write(path, b)
	if code := Run(args, &stdout, &stderr); code == 0 {
		t.Fatal("tag-only image accepted")
	}
}

const backupPluginManifest = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: {{ quote .Box }}}
spec:
  members: [{kind: Workload, name: operator}]
  apiAccess: {scope: objects}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: operator}
spec:
  image: {{ quote .Image }}
  replicas: 1
  scaling: {mode: manual}
  resources: {requests: {cpu: 25m, memory: 32Mi}}
  env: [{name: KONTINER_API_URL, value: {{ quote .APIURL }}}]
`

const backupAgentManifest = `apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: agent}
spec:
  image: {{ quote .Image }}
  args: [agent]
  replicas: 1
  scaling: {mode: manual}
  resources: {requests: {cpu: 10m, memory: 16Mi}}
  env: [{name: KONTINER_API_URL, value: {{ quote .APIURL }}}]
`

// A descriptor with kinds installs one cluster-wide plugin: no --box, its
// kinds registered with its Box as owner, then its Box applied.
func TestSetupClusterWidePlugin(t *testing.T) {
	tmp := t.TempDir()
	desc := pluginDescriptor{Name: "backup", Version: "v0.1.0", API: "v1",
		Image: "registry.example/backup@sha256:" + strings.Repeat("c", 64),
		Kinds: []pluginKind{{Kind: "Backup", Group: "backup.example.io", Version: "v1",
			Schema: json.RawMessage(`{"type": "object", "required": ["volume"]}`)}},
		Operator: &pluginPart{Manifest: "operator.yaml.tmpl"}, BoxAgent: &pluginPart{Manifest: "agent.yaml.tmpl"}}
	b, _ := json.Marshal(desc)
	path := filepath.Join(tmp, "backup.json")
	for name, body := range map[string]string{"backup.json": string(b), "operator.yaml.tmpl": backupPluginManifest, "agent.yaml.tmpl": backupAgentManifest} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := []string{"setup", "backup", "--descriptor", path, "--api-url", "https://master.example"}
	if code, _, errout := run(append(base, "--box", "notes", "--print")...); code != deploy.ExitInvalid || !strings.Contains(errout, "cluster-wide") {
		t.Fatalf("--box accepted: %d %s", code, errout)
	}
	code, out, errout := run(append(base, "--print")...)
	if code != 0 || !strings.Contains(out, `metadata: {name: "plugin-backup"}`) || !strings.Contains(out, "scope: objects") ||
		!strings.Contains(out, "# boxAgent: the master runs it as backup-agent") || !strings.Contains(out, "args: [agent]") {
		t.Fatalf("print: %d %s %s", code, out, errout)
	}

	e := startAPI(t)
	t.Cleanup(func() { _ = e.m.Close() })
	if code, _, errout := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(errout)
	}
	oldPoll := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = oldPoll })
	code, out, errout = run(append(base, "--timeout", "25ms")...)
	if code != deploy.ExitTimeout || !strings.Contains(out, "kind Backup (backup.example.io/v1) registered, owned by plugin-backup") ||
		!strings.Contains(out, "its agent backup-agent runs in each Box with objects of Backup") {
		t.Fatalf("install: %d %s %s", code, out, errout)
	}
	if p, err := e.m.GetPlugin("backup"); err != nil || p.Agent == nil || p.Agent.Image != desc.Image || p.Box != "plugin-backup" {
		t.Fatalf("plugin: %+v %v", p, err)
	}
	def, err := e.m.GetKind("Backup")
	if err != nil || def.Owner != "plugin-backup" || def.Group != "backup.example.io" {
		t.Fatalf("kind: %+v %v", def, err)
	}
	if _, err := e.m.GetBox("plugin-backup"); err != nil {
		t.Fatalf("plugin Box: %v", err)
	}

	notes := filepath.Join(tmp, "notes.yaml")
	if err := os.WriteFile(notes, []byte(`apiVersion: kontiner.io/v1alpha1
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
spec: {volume: data}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errout := run("apply", "-f", notes); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errout)
	}
	if rec, err := e.m.GetBox("notes"); err != nil || len(rec.Bundle.Agents) != 1 || rec.Bundle.Agents[0].Workload != "backup-agent" {
		t.Fatalf("notes agent: %+v %v", rec.Bundle.Agents, err)
	}
	if code, out, errout := run("describe", "kind", "Backup"); code != 0 || !strings.Contains(out, "Kind:  Kind") || !strings.Contains(out, "plugin-backup") {
		t.Errorf("describe kind: %d %s %s", code, out, errout)
	}
	if code, out, errout := run("describe", "plugin", "backup"); code != 0 || !strings.Contains(out, "Kind:  Plugin") || !strings.Contains(out, "plugin-backup") {
		t.Errorf("describe plugin: %d %s %s", code, out, errout)
	}
	if code, _, errout := run("describe", "objects", "nightly"); code != deploy.ExitInvalid {
		t.Errorf("describe objects: %d %s", code, errout)
	}
	if code, out, errout := run("get", "plugins"); code != 0 || !strings.Contains(out, "backup-agent") || !strings.Contains(out, "plugin-backup") {
		t.Errorf("get plugins: %d %s %s", code, out, errout)
	}
	if code, out, errout := run("get", "kinds"); code != 0 || !strings.Contains(out, "Backup") || !strings.Contains(out, "backup.example.io/v1") || !strings.Contains(out, "plugin-backup") {
		t.Errorf("get kinds: %d %s %s", code, out, errout)
	}
	for _, args := range [][]string{{"get", "backups"}, {"get", "objects", "Backup", "-b", "notes"}} {
		if code, out, errout := run(args...); code != 0 || !strings.Contains(out, "notes") || !strings.Contains(out, "nightly") {
			t.Errorf("%v: %d %s %s", args, code, out, errout)
		}
	}
	if code, _, errout := run("get", "restores"); code != deploy.ExitInvalid || !strings.Contains(errout, "unknown kind") {
		t.Errorf("unknown kind: %d %s", code, errout)
	}
}

// The sample plugin in plugins/uptime installs as written, and its example
// Box gets the agent.
func TestSetupUptimeSample(t *testing.T) {
	dir := filepath.Join("..", "..", "plugins", "uptime")
	base := []string{"setup", "uptime", "--descriptor", filepath.Join(dir, "descriptor.json"), "--api-url", "https://master.example"}
	code, out, errout := run(append(base, "--print")...)
	if code != 0 || !strings.Contains(out, "args: [operator]") || !strings.Contains(out, "args: [agent]") {
		t.Fatalf("print: %d %s %s", code, out, errout)
	}
	e := startAPI(t)
	t.Cleanup(func() { _ = e.m.Close() })
	if code, _, errout := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(errout)
	}
	oldPoll := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = oldPoll })
	if code, out, errout := run(append(base, "--timeout", "25ms")...); code != deploy.ExitTimeout || !strings.Contains(out, "its agent uptime-agent runs in each Box with objects of UptimeCheck") {
		t.Fatalf("install: %d %s %s", code, out, errout)
	}
	if code, out, errout := run("apply", "-f", filepath.Join(dir, "example-box.yaml"), "--timeout", "25ms"); code != 0 && code != deploy.ExitTimeout {
		t.Fatalf("apply example: %d %s %s", code, out, errout)
	}
	rec, err := e.m.GetBox("notes")
	if err != nil || len(rec.Bundle.Agents) != 1 || rec.Bundle.Agents[0].Workload != "uptime-agent" {
		t.Fatalf("example Box agents: %+v %v", rec.Bundle.Agents, err)
	}
}
