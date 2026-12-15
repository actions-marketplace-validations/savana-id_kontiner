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
