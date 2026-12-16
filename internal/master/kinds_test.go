package master

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

const backupSchema = `{"type": "object", "required": ["volume"], "additionalProperties": false,
  "properties": {"volume": {"type": "string"}, "keep": {"type": "integer", "minimum": 1}}}`

func backupKind() KindDef {
	return KindDef{Kind: "Backup", Group: "backup.example.io", Version: "v1", Owner: "plugin-backup", Schema: json.RawMessage(backupSchema)}
}

// notesWith is a Box with one workload and the given Backup objects (name:
// spec as YAML flow).
func notesWith(objects map[string]string) string {
	members := "{kind: Workload, name: web}"
	docs := ""
	for name, spec := range objects {
		members += ", {kind: Backup, name: " + name + "}"
		docs += "---\napiVersion: backup.example.io/v1\nkind: Backup\nmetadata: {name: " + name + "}\nspec: " + spec + "\n"
	}
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: notes}
spec: {members: [` + members + `]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 1
  scaling: {mode: manual}
  resources: {requests: {cpu: 100m, memory: 64Mi}}
` + docs
}

func (l *lab) applyObjects(objects map[string]string) (ApplyResult, error) {
	l.t.Helper()
	b, err := manifest.Parse(strings.NewReader(notesWith(objects)))
	if err != nil {
		l.t.Fatal(err)
	}
	return l.m.ApplyBox(b, "", "ops/ci")
}

func TestRegisterKindValidates(t *testing.T) {
	l := newLab(t, node("a", 8000))
	for name, def := range map[string]KindDef{
		"builtin kind":   {Kind: "Workload", Group: "x.example.io", Version: "v1", Owner: "plugin-x"},
		"lowercase kind": {Kind: "backup", Group: "x.example.io", Version: "v1", Owner: "plugin-x"},
		"no dot group":   {Kind: "Backup", Group: "backup", Version: "v1", Owner: "plugin-x"},
		"kontiner group": {Kind: "Backup", Group: "x.kontiner.io", Version: "v1", Owner: "plugin-x"},
		"bad version":    {Kind: "Backup", Group: "x.example.io", Version: "1", Owner: "plugin-x"},
		"owner":          {Kind: "Backup", Group: "x.example.io", Version: "v1", Owner: "notes"},
		"schema":         {Kind: "Backup", Group: "x.example.io", Version: "v1", Owner: "plugin-x", Schema: json.RawMessage(`{"oneOf": []}`)},
	} {
		if _, err := l.m.RegisterKind(def, l.now); !errors.Is(err, ErrInvalidKind) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := l.m.RegisterKind(backupKind(), l.now); err != nil {
		t.Fatal(err)
	}
	other := backupKind()
	other.Owner = "plugin-other"
	if _, err := l.m.RegisterKind(other, l.now); !errors.Is(err, ErrKindInUse) {
		t.Errorf("second owner: %v", err)
	}
}

func TestObjectsApplyCheckedAgainstKind(t *testing.T) {
	l := newLab(t, node("a", 8000))
	if _, err := l.applyObjects(map[string]string{"nightly": "{volume: data}"}); !errors.Is(err, manifest.ErrInvalid) || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("unregistered kind: %v", err)
	}
	if _, err := l.m.RegisterKind(backupKind(), l.now); err != nil {
		t.Fatal(err)
	}
	_, err := l.applyObjects(map[string]string{"nightly": "{volume: data, keep: 0, extra: 1}"})
	if !errors.Is(err, manifest.ErrInvalid) || !strings.Contains(err.Error(), "spec.keep: must be at least 1") || !strings.Contains(err.Error(), "spec.extra: is not allowed") {
		t.Fatalf("schema: %v", err)
	}
	r, err := l.applyObjects(map[string]string{"nightly": "{volume: data, keep: 7}"})
	if err != nil {
		t.Fatal(err)
	}
	if op := l.until(r.Operation.ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	list, err := l.m.ListObjects("Backup", nil)
	if err != nil || len(list.Items) != 1 || list.Items[0].Box != "notes" || string(list.Items[0].Spec) != `{"keep":7,"volume":"data"}` {
		t.Fatalf("list: %+v %v", list, err)
	}

	// A schema that existing objects break is refused; one they fit is not.
	stricter := backupKind()
	stricter.Schema = json.RawMessage(`{"type": "object", "properties": {"keep": {"type": "integer", "maximum": 3}}}`)
	if _, err := l.m.RegisterKind(stricter, l.now); !errors.Is(err, ErrKindInUse) {
		t.Errorf("stricter schema: %v", err)
	}
	if err := l.m.DeleteKind("Backup"); !errors.Is(err, ErrKindInUse) {
		t.Errorf("delete in use: %v", err)
	}
}

func TestWatchObjects(t *testing.T) {
	l := newLab(t, node("a", 8000))
	if _, err := l.m.RegisterKind(backupKind(), l.now); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := l.m.WatchObjects(ctx, "Backup", 0, time.Second, nil)
	if err != nil || len(first.Items) != 0 || !first.Changed {
		t.Fatalf("initial: %+v %v", first, err)
	}
	// Nothing changes: the watch ends at its deadline with the same list.
	idle, err := l.m.WatchObjects(ctx, "Backup", first.Version, 50*time.Millisecond, nil)
	if err != nil || idle.Changed || idle.Version != first.Version {
		t.Fatalf("idle: %+v %v", idle, err)
	}

	// An apply wakes a waiting watcher at once.
	type res struct {
		list ObjectList
		err  error
		took time.Duration
	}
	got := make(chan res, 1)
	go func() {
		start := time.Now()
		list, err := l.m.WatchObjects(ctx, "Backup", first.Version, 10*time.Second, nil)
		got <- res{list, err, time.Since(start)}
	}()
	time.Sleep(50 * time.Millisecond)
	r, err := l.applyObjects(map[string]string{"nightly": "{volume: data}"})
	if err != nil {
		t.Fatal(err)
	}
	w := <-got
	if w.err != nil || !w.list.Changed || len(w.list.Items) != 1 || w.took > 5*time.Second {
		t.Fatalf("woken: %+v %v after %s", w.list, w.err, w.took)
	}
	l.until(r.Operation.ID, nil)

	// A change elsewhere in the Box is not a change of the kind.
	ver := w.list.Version
	b, _ := manifest.Parse(strings.NewReader(strings.Replace(notesWith(map[string]string{"nightly": "{volume: data}"}), "web:1", "web:2", 1)))
	r, err = l.m.ApplyBox(b, "", "ops/ci")
	if err != nil {
		t.Fatal(err)
	}
	l.until(r.Operation.ID, nil)
	if v, _ := l.m.objectVersion("Backup"); v != ver {
		t.Errorf("image change bumped the kind: %d -> %d", ver, v)
	}

	// Status: only for an existing object, kept with the list.
	if err := l.m.SetObjectStatus("Backup", "notes", "nightly", json.RawMessage(`{"last": "ok"}`), 1, l.now); err != nil {
		t.Fatal(err)
	}
	if err := l.m.SetObjectStatus("Backup", "notes", "weekly", json.RawMessage(`{}`), 1, l.now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("status of a missing object: %v", err)
	}
	if err := l.m.SetObjectStatus("Backup", "notes", "nightly", json.RawMessage(`"ok"`), 1, l.now); !errors.Is(err, ErrInvalidKind) {
		t.Errorf("non-object status: %v", err)
	}
	list, _ := l.m.ListObjects("Backup", nil)
	if st := list.Items[0].Status; st == nil || string(st.Status) != `{"last":"ok"}` {
		t.Errorf("status: %+v", st)
	}

	// Deleting the Box removes its objects and their statuses, and wakes
	// the watchers.
	op, err := l.m.DeleteBox("notes", "", "ops/ci")
	if err != nil {
		t.Fatal(err)
	}
	l.until(op.ID, nil)
	after, err := l.m.WatchObjects(ctx, "Backup", ver, time.Second, nil)
	if err != nil || !after.Changed || len(after.Items) != 0 {
		t.Fatalf("after delete: %+v %v", after, err)
	}
	if st, _ := l.m.KV.List(objStatusPrefix("Backup")); len(st) != 0 {
		t.Errorf("statuses kept: %v", st)
	}
	if err := l.m.DeleteKind("Backup"); err != nil {
		t.Errorf("delete unused kind: %v", err)
	}
}

func TestObjectKinds(t *testing.T) {
	obj := func(kind, name, spec string) manifest.Object {
		return manifest.Object{APIVersion: "x.example.io/v1", Kind: kind, Name: name, Spec: json.RawMessage(spec)}
	}
	old := &manifest.Bundle{Objects: []manifest.Object{obj("A", "a", `{}`), obj("B", "b", `{"x":1}`), obj("C", "c", `{}`)}}
	cur := &manifest.Bundle{Objects: []manifest.Object{obj("A", "a", `{}`), obj("B", "b", `{"x":2}`), obj("D", "d", `{}`)}}
	if got := strings.Join(objectKinds(old, cur), ","); got != "B,C,D" {
		t.Errorf("got %s", got)
	}
}
