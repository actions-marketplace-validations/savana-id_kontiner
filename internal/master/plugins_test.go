package master

import (
	"errors"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
)

func (l *lab) registerBackupPlugin(image string) {
	l.t.Helper()
	if _, err := l.m.RegisterKind(backupKind(), l.now); err != nil {
		l.t.Fatal(err)
	}
	agent := manifest.WorkloadSpec{Image: "registry.lab.example/backup:" + image, Replicas: 1, Args: []string{"agent"},
		Scaling:   manifest.Scaling{Mode: "manual"},
		Resources: manifest.Resources{Requests: manifest.ResourceList{CPU: "10m", Memory: "16Mi"}},
		Env:       []manifest.EnvVar{{Name: "KONTINER_BOX", Value: "spoofed"}}}
	if _, err := l.m.RegisterPlugin(PluginDef{Name: "backup", Box: "plugin-backup", Version: "v0.1.0", Kinds: []string{"Backup"}, Agent: &agent}, l.now); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) notes() BoxRecord {
	l.t.Helper()
	rec, err := l.m.GetBox("notes")
	if err != nil {
		l.t.Fatal(err)
	}
	return rec
}

func (l *lab) applyNotes(objects map[string]string) {
	l.t.Helper()
	r, err := l.applyObjects(objects)
	if err != nil {
		l.t.Fatal(err)
	}
	l.until(r.Operation.ID, nil)
}

func agentSpec(rec BoxRecord) *manifest.WorkloadSpec {
	for _, w := range rec.Bundle.Workloads {
		if w.Name == "backup-agent" {
			return &w.Spec
		}
	}
	return nil
}

func TestBoxAgentFollowsObjects(t *testing.T) {
	l := newLab(t, node("a", 8000))
	l.registerBackupPlugin("1")

	// No object: no agent.
	l.applyNotes(nil)
	if agentSpec(l.notes()) != nil {
		t.Fatal("agent without objects")
	}

	// The first object adds the agent, with the Box's identity in its env.
	l.applyNotes(map[string]string{"nightly": "{volume: data}"})
	rec := l.notes()
	spec := agentSpec(rec)
	if spec == nil || rec.Bundle.Agents[0] != (manifest.AgentRef{Plugin: "backup", Workload: "backup-agent"}) {
		t.Fatalf("no agent: %+v", rec.Bundle.Agents)
	}
	env := map[string]string{}
	for _, e := range spec.Env {
		env[e.Name] = e.Value
	}
	if env["KONTINER_BOX"] != "notes" || env["KONTINER_PLUGIN"] != "backup" || len(spec.Env) != 2 {
		t.Errorf("agent env: %+v", spec.Env)
	}
	// Only the agent gets an API identity, and it is a current agent.
	all, _, _ := l.m.assignments()
	agents := 0
	for _, a := range all {
		if a.Stop || a.Box != "notes" {
			continue
		}
		plugin, isAgent := rec.CurrentAgentAssignment(a)
		switch a.Workload {
		case "backup-agent":
			agents++
			if !a.APIAccess || !isAgent || plugin != "backup" || rec.CurrentPluginAssignment(a) {
				t.Errorf("agent assignment: api %v agent %v %q", a.APIAccess, isAgent, plugin)
			}
		default:
			if a.APIAccess || isAgent {
				t.Errorf("user workload %s got API access", a.Workload)
			}
		}
	}
	if agents != 1 {
		t.Fatalf("%d agent instance(s)", agents)
	}
	// Applying the same manifest again changes nothing.
	r, err := l.applyObjects(map[string]string{"nightly": "{volume: data}"})
	if err != nil || r.Changed {
		t.Fatalf("re-apply: changed %v %v", r.Changed, err)
	}
	l.until(r.Operation.ID, nil)

	// A plugin upgrade rolls the agent to the new image.
	l.registerBackupPlugin("2")
	if err := l.m.SyncAgents(); err != nil {
		t.Fatal(err)
	}
	l.settle()
	if spec := agentSpec(l.notes()); spec == nil || !strings.HasSuffix(spec.Image, ":2") {
		t.Fatalf("upgrade: %+v", spec)
	}
	if err := l.m.SyncAgents(); err != nil {
		t.Fatal(err)
	}
	if open, _ := l.m.OpenBoxes(); len(open) != 0 {
		t.Errorf("an agent pass with nothing to do started %v", open)
	}

	// The agent is the plugin's: no patch, no workload of that name.
	if _, err := l.m.PatchWorkload("notes", "backup-agent", []byte(`{"replicas": 2}`), 0, "", "ops/sdk"); !errors.Is(err, ErrInvalidPatch) {
		t.Errorf("patched the agent: %v", err)
	}
	doc := strings.Replace(notesWith(nil), "name: web}]", "name: web}, {kind: Workload, name: backup-agent}]", 1) +
		"---\napiVersion: kontiner.io/v1alpha1\nkind: Workload\nmetadata: {name: backup-agent}\nspec: {image: registry.lab.example/x:1, replicas: 1, scaling: {mode: manual}, resources: {requests: {cpu: 10m, memory: 16Mi}}}\n"
	b, err := manifest.Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.m.ApplyBox(b, "", "ops/ci"); !errors.Is(err, manifest.ErrInvalid) || !strings.Contains(err.Error(), "reserved for the agent of plugin backup") {
		t.Errorf("reserved name: %v", err)
	}

	// The last object gone, the agent goes too, and the plugin can be removed.
	if err := l.m.DeletePlugin("backup"); !errors.Is(err, ErrKindInUse) {
		t.Errorf("deleted a plugin in use: %v", err)
	}
	l.applyNotes(nil)
	if agentSpec(l.notes()) != nil || len(l.notes().Bundle.Agents) != 0 {
		t.Fatal("agent kept without objects")
	}
	if err := l.m.DeletePlugin("backup"); err != nil {
		t.Errorf("delete plugin: %v", err)
	}
}

func TestRegisterPluginChecks(t *testing.T) {
	l := newLab(t, node("a", 8000))
	if _, err := l.m.RegisterKind(backupKind(), l.now); err != nil {
		t.Fatal(err)
	}
	ok := manifest.WorkloadSpec{Image: "registry.lab.example/backup:1", Replicas: 1, Scaling: manifest.Scaling{Mode: "manual"},
		Resources: manifest.Resources{Requests: manifest.ResourceList{CPU: "10m", Memory: "16Mi"}}}
	twice := ok
	twice.Replicas = 2
	withVolume := ok
	withVolume.Volumes = []manifest.VolumeMount{{Name: "d", MountPath: "/d"}}
	for name, def := range map[string]PluginDef{
		"unknown kind":  {Name: "backup", Box: "plugin-backup", Kinds: []string{"Restore"}},
		"not the owner": {Name: "backup", Box: "plugin-other", Kinds: []string{"Backup"}},
		"no kinds":      {Name: "backup", Box: "plugin-backup"},
		"two replicas":  {Name: "backup", Box: "plugin-backup", Kinds: []string{"Backup"}, Agent: &twice},
		"volumes":       {Name: "backup", Box: "plugin-backup", Kinds: []string{"Backup"}, Agent: &withVolume},
	} {
		if _, err := l.m.RegisterPlugin(def, l.now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := l.m.RegisterPlugin(PluginDef{Name: "backup", Box: "plugin-backup", Kinds: []string{"Backup"}, Agent: &ok}, l.now); err != nil {
		t.Fatal(err)
	}
	if _, err := l.m.RegisterPlugin(PluginDef{Name: "copycat", Box: "plugin-backup", Kinds: []string{"Backup"}}, l.now); !errors.Is(err, ErrKindInUse) {
		t.Errorf("second plugin for the same kind: %v", err)
	}
	// A Box whose own workload has the agent's name blocks the agent.
	b, err := manifest.Parse(strings.NewReader(strings.ReplaceAll(notesWith(nil), "name: web}", "name: probe-agent}")))
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.m.ApplyBox(b, "", "ops/ci")
	if err != nil {
		t.Fatal(err)
	}
	l.until(r.Operation.ID, nil)
	if _, err := l.m.RegisterKind(KindDef{Kind: "Probe", Group: "probe.example.io", Version: "v1", Owner: "plugin-probe"}, l.now); err != nil {
		t.Fatal(err)
	}
	if _, err := l.m.RegisterPlugin(PluginDef{Name: "probe", Box: "plugin-probe", Kinds: []string{"Probe"}, Agent: &ok}, l.now); !errors.Is(err, ErrKindInUse) {
		t.Errorf("agent name taken by Box notes: %v", err)
	}
}
