package master

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
)

func (l *lab) revisions(before int64, limit int) ([]Revision, int64) {
	l.t.Helper()
	revs, next, err := l.m.BoxRevisions("shop", before, limit)
	if err != nil {
		l.t.Fatal(err)
	}
	return revs, next
}

func TestBoxRevisions(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["job"], l.behave["bad"] = "done", "fail"
	doc := func(cron, image, env string) string {
		d := cronDoc(cron, "job", "", true)
		return strings.Replace(strings.Replace(d, "/web:1\n", "/web:"+image+"\n", 1), "  replicas: 1\n", "  replicas: 1\n"+env, 1)
	}
	run := func(op operation.Operation) { l.t.Helper(); l.until(op.ID, nil) }
	const hidden = "hunter2-value"
	first := l.applyDoc(doc("0 * * * *", "1.0", ""))
	run(first)
	run(l.applyDoc(doc("5 * * * *", "2.0", "  env: [{name: TOKEN, value: "+hidden+"}]\n  args: ["+hidden+"]\n")))
	r, err := l.m.RestartWorkload("shop", "web", l.now, "", "deployer/ci")
	if err != nil {
		t.Fatal(err)
	}
	run(r.Operation)
	if r, err = l.m.PatchWorkload("shop", "web", []byte(`{"replicas":2}`), 0, "", AutoscalerCaller); err != nil {
		t.Fatal(err)
	}
	run(r.Operation)
	if r, err = l.m.RollbackBox("shop", 1, 0, "", "operator/alice"); err != nil {
		t.Fatal(err)
	}
	run(r.Operation)
	// The rollback keeps the replicas that the autoscaler chose. Applying
	// what is there then records nothing and changes no entry.
	run(l.applyDoc(doc("0 * * * *", "1.0", "")))
	run(l.applyDoc(doc("0 * * * *", "bad", "")))

	revs, next := l.revisions(0, 50)
	if next != 0 || len(revs) != 6 {
		t.Fatalf("%d revisions, next %d: %+v", len(revs), next, revs)
	}
	var got []string
	for _, r := range revs {
		if r.CreatedAt.IsZero() || r.Operation == "" {
			t.Errorf("revision %d: %+v", r.Revision, r)
		}
		s := fmt.Sprintf("%d %s %s %s", r.Revision, r.Action, r.Caller, r.Phase)
		for _, c := range r.Changes {
			s += fmt.Sprintf(" | %s %s %s", c.Kind, c.Name, c.Change)
			for _, f := range c.Fields {
				s += " " + f.Name
				if f.From+f.To != "" {
					s += "=" + f.From[strings.LastIndex(f.From, ":")+1:] + ">" + f.To[strings.LastIndex(f.To, ":")+1:]
				}
			}
		}
		got = append(got, s)
	}
	want := []string{
		"6 apply ops/ci Failed | Workload web changed image=1.0>bad",
		"5 rollback operator/alice Succeeded | Workload web changed args env image=2.0>1.0 | CronJob backup changed schedule",
		"4 change " + AutoscalerCaller + " Succeeded | Workload web changed replicas=1>2",
		"3 restart deployer/ci Succeeded | Workload web changed restartedAt",
		"2 apply ops/ci Succeeded | Workload web changed args env image=1.0>2.0 | CronJob backup changed schedule",
		"1 apply ops/ci Succeeded | Workload web added | CronJob backup added",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !revs[0].Current || revs[0].LastSucceeded || !revs[1].LastSucceeded || revs[1].Current || revs[1].RolledBackTo != 1 || revs[0].Reason == "" {
		t.Errorf("marks: %+v %+v", revs[0], revs[1])
	}
	if raw, _ := json.Marshal(revs); strings.Contains(string(raw), hidden) {
		t.Errorf("a value is shown: %s", raw)
	}

	// Pages hold every revision once, and compare across their edges.
	var paged []Revision
	for before := int64(0); ; {
		page, next := l.revisions(before, 4)
		paged = append(paged, page...)
		if before = next; next == 0 {
			break
		}
		if len(page) != 4 {
			t.Fatalf("page of %d", len(page))
		}
	}
	if !reflect.DeepEqual(paged, revs) {
		t.Errorf("pages differ:\n%+v\n%+v", paged, revs)
	}
	if page, next := l.revisions(0, 6); len(page) != 6 || next != 0 {
		t.Errorf("a full last page: %d, next %d", len(page), next)
	}
	if page, _ := l.revisions(99, 1); len(page) != 1 || page[0].Revision != 6 {
		t.Errorf("beyond the newest: %+v", page)
	}
	if page, _ := l.revisions(1, 5); page == nil || len(page) != 0 {
		t.Errorf("before the first: %+v", page)
	}

	// A revision of an older master names no operation or action: its
	// operation is the first bound to it.
	rec, _ := l.m.BoxRevision("shop", 1)
	rec.Operation, rec.Action = "", ""
	raw, _ := json.Marshal(rec)
	if _, err := l.m.KV.Put(boxRevKey("shop", 1), raw, -1); err != nil {
		t.Fatal(err)
	}
	if page, _ := l.revisions(2, 1); page[0].Operation != first.ID || page[0].Caller != "ops/ci" || page[0].Action != "" {
		t.Errorf("older record: %+v", page[0])
	}
	if _, _, err := l.m.BoxRevisions("none", 0, 5); err == nil {
		t.Error("no such box")
	}
}

func TestBundleChanges(t *testing.T) {
	w := func(s manifest.WorkloadSpec) []manifest.Named[manifest.WorkloadSpec] {
		return []manifest.Named[manifest.WorkloadSpec]{{Name: "web", Spec: s}}
	}
	old := &manifest.Bundle{Box: "shop", Volumes: []string{"a", "b"}, Workloads: w(manifest.WorkloadSpec{Image: "i"}),
		CronJobs: []manifest.Named[manifest.CronJobSpec]{{Name: "j", Spec: manifest.CronJobSpec{Job: manifest.WorkloadSpec{Image: "x:1"}}}},
		Objects:  []manifest.Object{{Kind: "Cert", Name: "c", Spec: json.RawMessage(`{"key":"s3cret"}`)}, {Kind: "Cert", Name: "same", Spec: json.RawMessage(`{"a":1,"b":2}`)}}}
	now := &manifest.Bundle{Box: "shop", Volumes: []string{"b", "c"}, APIAccess: &manifest.APIAccess{Scope: "s3cret"},
		Workloads: w(manifest.WorkloadSpec{Image: "i", ConfigFiles: []manifest.File{{Path: "/s3cret"}}, ConfigEnv: []manifest.EnvVar{{Name: "A", Value: "s3cret"}},
			SecretVersions: map[string]string{"s": "s3cret"}}),
		CronJobs: []manifest.Named[manifest.CronJobSpec]{{Name: "j", Spec: manifest.CronJobSpec{Job: manifest.WorkloadSpec{Image: "x:2",
			Env: []manifest.EnvVar{{Name: "A", Value: "s3cret"}}}}}},
		Objects: []manifest.Object{{Kind: "Cert", Name: "c", Spec: json.RawMessage(`{"key":"s3cret2"}`)}, {Kind: "Cert", Name: "same", Spec: json.RawMessage(`{"b":2,"a":1}`)}}}
	raw, _ := json.Marshal(bundleChanges(old, now))
	want := `[{"kind":"Box","name":"shop","change":"changed","fields":[{"name":"apiAccess"}]},` +
		`{"kind":"Workload","name":"web","change":"changed","fields":[{"name":"configContents"},{"name":"secretContents"}]},` +
		`{"kind":"CronJob","name":"j","change":"changed","fields":[{"name":"job.env"},{"name":"job.image","from":"x:1","to":"x:2"}]},` +
		`{"kind":"Volume","name":"c","change":"added"},{"kind":"Volume","name":"a","change":"removed"},` +
		`{"kind":"Cert","name":"c","change":"changed"}]`
	if string(raw) != want {
		t.Errorf("got  %s\nwant %s", raw, want)
	}
	if raw, _ := json.Marshal(bundleChanges(now, now)); string(raw) != "[]" {
		t.Errorf("no change: %s", raw)
	}
}
