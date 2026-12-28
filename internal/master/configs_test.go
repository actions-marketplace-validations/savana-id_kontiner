package master

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

const configRefs = "  configs: [{ref: app, mountPath: /etc/app}]\n  configEnvFrom: [{ref: env}]\n"

func (l *lab) liveSpecs() []manifest.WorkloadSpec {
	all, _, _ := l.m.assignments()
	var out []manifest.WorkloadSpec
	for _, a := range all {
		if !a.Stop {
			out = append(out, a.Spec)
		}
	}
	return out
}

func TestConfigResolvedIntoSpec(t *testing.T) {
	l := newLab(t, node("a", 4000))
	b, err := manifest.Parse(strings.NewReader(shop("1", 2, configRefs)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.m.ApplyBox(b, "", "ops/ci"); !errors.Is(err, manifest.ErrInvalid) || !strings.Contains(err.Error(), "kt config set shop app") {
		t.Fatalf("apply without the Configs: %v", err)
	}
	for name, data := range map[string]map[string]string{"app": {"app.conf": "a=1\n"}, "env": {"MODE": "x"}} {
		res, err := l.m.PutConfig("shop", name, "", "ops/ci", sdk.BoxConfigUpdate{Data: data})
		if err != nil || res.Rollout != nil || len(res.Users) != 0 {
			t.Fatalf("put %s before the Box: %v %+v", name, err, res)
		}
	}
	if op := l.until(l.applyDoc(shop("1", 2, configRefs)).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	for _, s := range l.liveSpecs() {
		if len(s.ConfigFiles) != 1 || s.ConfigFiles[0] != (manifest.File{Path: "/etc/app/app.conf", Content: "a=1\n"}) ||
			len(s.ConfigEnv) != 1 || s.ConfigEnv[0] != (manifest.EnvVar{Name: "MODE", Value: "x"}) {
			t.Fatalf("spec = %+v %+v", s.ConfigFiles, s.ConfigEnv)
		}
	}
	// Applying the same manifest again records nothing new.
	l.until(l.applyDoc(shop("1", 2, configRefs)).ID, nil)
	if rec, _ := l.m.GetBox("shop"); rec.Revision != 1 {
		t.Errorf("re-apply recorded revision %d", rec.Revision)
	}
	// A key that is not an env name cannot be used by configEnvFrom.
	if _, err := l.m.PutConfig("shop", "env", "", "ops/ci", sdk.BoxConfigUpdate{Data: map[string]string{"bad.name": "x"}}); !errors.Is(err, manifest.ErrInvalid) {
		t.Errorf("env Config with a bad key: %v", err)
	}
	if c, _ := l.m.GetConfig("shop", "env"); c.Data["MODE"] != "x" {
		t.Errorf("a rejected change was stored: %v", c.Data)
	}
	if err := l.m.DeleteConfig("shop", "app"); !errors.Is(err, ErrConfigInUse) {
		t.Errorf("delete in use: %v", err)
	}
}

// Editing a Config rolls out the workloads that use it, with the usual
// rolling-update bounds; setting the same values again does nothing.
func TestConfigEditRollsOut(t *testing.T) {
	l := newLab(t, node("a", 4000))
	for name, data := range map[string]map[string]string{"app": {"app.conf": "a=1\n"}, "env": {"MODE": "x"}} {
		if _, err := l.m.PutConfig("shop", name, "", "ops/ci", sdk.BoxConfigUpdate{Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	l.until(l.applyDoc(shop("1", 2, configRefs)).ID, nil)
	before := ids(l)
	res, err := l.m.PutConfig("shop", "app", "", "ops/ci", sdk.BoxConfigUpdate{Data: map[string]string{"app.conf": "a=2\n"}})
	if err != nil || res.Rollout == nil || res.Busy || len(res.Users) != 1 || res.Users[0] != "web" {
		t.Fatalf("edit: %v %+v", err, res)
	}
	op := l.until(res.Rollout.Operation.ID, l.bounds(2, 3))
	if rec, _ := l.m.GetBox("shop"); op.Phase != operation.Succeeded || rec.Revision != 2 {
		t.Fatalf("rollout: %s %q revision %d", op.Phase, op.Reason, rec.Revision)
	}
	for id := range ids(l) {
		if before[id] {
			t.Errorf("instance %s was not replaced", id)
		}
	}
	for _, s := range l.liveSpecs() {
		if s.ConfigFiles[0].Content != "a=2\n" {
			t.Errorf("instance runs %q", s.ConfigFiles[0].Content)
		}
	}
	res, err = l.m.PutConfig("shop", "app", "", "ops/ci", sdk.BoxConfigUpdate{Data: map[string]string{"app.conf": "a=2\n"}})
	if err != nil || res.Rollout != nil || res.Busy {
		t.Errorf("same values: %v %+v", err, res)
	}

	// With another operation in progress, the edit is saved, and the
	// controller rolls it out once that operation ends.
	busy := l.applyDoc(shop("2", 2, configRefs))
	res, err = l.m.PutConfig("shop", "app", "", "ops/ci", sdk.BoxConfigUpdate{Data: map[string]string{"app.conf": "a=3\n"}})
	if err != nil || !res.Busy || res.Rollout != nil {
		t.Fatalf("busy: %v %+v", err, res)
	}
	l.until(busy.ID, nil)
	for range 8 {
		l.step()
	}
	for _, s := range l.liveSpecs() {
		if s.ConfigFiles[0].Content != "a=3\n" {
			t.Errorf("after the busy operation the instance runs %q", s.ConfigFiles[0].Content)
		}
	}
}

const secretRefs = "  secrets: [{ref: db, mountPath: /run/secrets/db}]\n"

func (l *lab) putSecret(value string) {
	l.t.Helper()
	if _, err := l.m.PutSecret("shop", "db", "", sdk.SecretUpdate{Values: map[string][]byte{"password": []byte(value)}}); err != nil {
		l.t.Fatal(err)
	}
}

// A changed Secret rolls out the workloads that use it; the spec holds a
// fingerprint, never the value. A change during another operation is
// rolled out by the controller once that operation ends.
func TestSecretChangeRollsOut(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.putSecret("one")
	l.until(l.applyDoc(shop("1", 2, secretRefs)).ID, nil)
	rec, _ := l.m.GetBox("shop")
	v1 := rec.Bundle.Workloads[0].Spec.SecretVersions["db"]
	if v1 == "" {
		t.Fatal("no Secret fingerprint recorded")
	}
	if res, err := l.m.RefreshBox("shop", "ops/ci"); err != nil || res.Rollout != nil || res.Busy {
		t.Fatalf("refresh without a change: %v %+v", err, res)
	}
	before := ids(l)
	l.putSecret("two")
	res, err := l.m.RefreshBox("shop", "ops/ci")
	if err != nil || res.Rollout == nil {
		t.Fatalf("refresh: %v %+v", err, res)
	}
	op := l.until(res.Rollout.Operation.ID, l.bounds(2, 3))
	rec, _ = l.m.GetBox("shop")
	if v2 := rec.Bundle.Workloads[0].Spec.SecretVersions["db"]; op.Phase != operation.Succeeded || v2 == v1 || v2 == "" {
		t.Fatalf("rollout %s; fingerprint %q -> %q", op.Phase, v1, v2)
	}
	for id := range ids(l) {
		if before[id] {
			t.Errorf("instance %s was not replaced", id)
		}
	}
	if raw, _ := json.Marshal(rec.Bundle); strings.Contains(string(raw), "two") {
		t.Error("the Secret value is in the revision")
	}

	busy := l.applyDoc(shop("2", 2, secretRefs))
	l.putSecret("three")
	if res, err := l.m.RefreshBox("shop", "ops/ci"); err != nil || !res.Busy {
		t.Fatalf("busy refresh: %v %+v", err, res)
	}
	l.until(busy.ID, nil)
	for range 5 {
		l.step()
	}
	rec, _ = l.m.GetBox("shop")
	if rec.Revision != 4 || rec.Bundle.Workloads[0].Spec.SecretVersions["db"] == v1 {
		t.Fatalf("pending refresh: revision %d", rec.Revision)
	}
	if items, _ := l.m.KV.List(refreshPrefix); len(items) != 0 {
		t.Errorf("refresh marker left: %v", items)
	}
}

// An ExternalConfig may be referenced before its first sync; a manual edit
// of a synced Config is refused, and a sync is only taken when newer.
func TestExternalConfig(t *testing.T) {
	l := newLab(t, node("a", 4000))
	doc := strings.Replace(shop("1", 1, "  configs: [{ref: app, mountPath: /etc/app}]\n"),
		"{kind: Service, name: web}]", "{kind: Service, name: web}, {kind: ExternalConfig, name: app}]", 1) +
		"---\napiVersion: kontiner.io/v1alpha1\nkind: ExternalConfig\nmetadata: {name: app}\nspec: {vaultPath: app}\n"
	l.until(l.applyDoc(doc).ID, nil)
	sync := func(v uint64, content string) ConfigApplied {
		t.Helper()
		res, err := l.m.PutConfig("shop", "app", "box:vault", "box:vault", sdk.BoxConfigUpdate{Data: map[string]string{"app.conf": content}, Source: "s", SourceVersion: v})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := sync(1, "v1")
	if res.Rollout == nil {
		t.Fatalf("first sync did not roll out: %+v", res)
	}
	l.until(res.Rollout.Operation.ID, nil)
	if res := sync(1, "stale"); res.Rollout != nil {
		t.Error("a sync of the same version rolled out")
	}
	if c, _ := l.m.GetConfig("shop", "app"); c.Data["app.conf"] != "v1" {
		t.Errorf("stale sync stored: %v", c.Data)
	}
	if _, err := l.m.PutConfig("shop", "app", "", "ops/ci", sdk.BoxConfigUpdate{Data: map[string]string{"app.conf": "x"}}); !errors.Is(err, ErrConfigManaged) {
		t.Errorf("manual edit of a synced Config: %v", err)
	}
	if _, err := l.m.PutConfig("shop", "app", "box:other", "box:other", sdk.BoxConfigUpdate{Data: map[string]string{"app.conf": "x"}, Source: "o", SourceVersion: 9}); err == nil {
		t.Error("another writer took over the Config")
	}
}

// A restored snapshot takes the store's revision back, so a later change gets
// the revision of one that is lost. It must not get its version too.
func TestConfigVersionAfterRestore(t *testing.T) {
	l := newLab(t, node("a", 4000))
	put := func(v string, at *string) (string, error) {
		res, err := l.m.PutConfig("shop", "app", "", "ops/ci", sdk.BoxConfigUpdate{Data: map[string]string{"MODE": v}, IfVersion: at})
		return res.Config.Version, err
	}
	kv := store.NewMemKV()
	l.m.KV = kv
	var snap bytes.Buffer
	if err := kv.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	lost, err := put("lost", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := kv.Restore(&snap); err != nil {
		t.Fatal(err)
	}
	now, err := put("now", nil)
	if err != nil {
		t.Fatal(err)
	}
	if a, b, _ := strings.Cut(lost, "-"); !strings.HasPrefix(now, a+"-") || strings.HasSuffix(now, "-"+b) {
		t.Fatalf("versions %s and %s", lost, now)
	}
	if _, err := put("late", &lost); !errors.Is(err, ErrStaleConfig) {
		t.Errorf("set at a lost version: %v", err)
	}
	if err := l.m.DeleteConfigAt("shop", "app", lost); !errors.Is(err, ErrStaleConfig) {
		t.Errorf("delete at a lost version: %v", err)
	}
	if err := l.m.DeleteConfigAt("shop", "app", now); err != nil {
		t.Errorf("delete: %v", err)
	}
}

// lateKV runs late once, after a Config is read.
type lateKV struct {
	store.KV
	late func()
}

func (k *lateKV) Get(key string) (store.Item, error) {
	it, err := k.KV.Get(key)
	if f := k.late; f != nil && strings.HasPrefix(key, configsPrefix) {
		k.late = nil
		f()
	}
	return it, err
}

// Someone changes the Config after its version was checked, and before the
// store is written.
func TestConfigVersionLateChange(t *testing.T) {
	l := newLab(t, node("a", 4000))
	kv := &lateKV{KV: l.m.KV}
	l.m.KV = kv
	put := func(v string, at *string) (string, error) {
		res, err := l.m.PutConfig("shop", "app", "", "ops/ci", sdk.BoxConfigUpdate{Data: map[string]string{"MODE": v}, IfVersion: at})
		return res.Config.Version, err
	}
	version := ""
	for i, change := range []func() error{
		func() error { _, err := put("mine", &version); return err }, // a new one
		func() error { _, err := put("mine", &version); return err },
		func() error { return l.m.DeleteConfigAt("shop", "app", version) },
	} {
		var late string
		kv.late = func() {
			var err error
			if late, err = put("late"+strings.Repeat("!", i), nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := change(); !errors.Is(err, ErrStaleConfig) {
			t.Errorf("change %d: %v", i, err)
		}
		if c, err := l.m.GetConfig("shop", "app"); err != nil || c.Version != late || !strings.HasPrefix(c.Data["MODE"], "late") {
			t.Fatalf("change %d: the late one is lost: %+v %v", i, c, err)
		}
		version = late
	}
}
