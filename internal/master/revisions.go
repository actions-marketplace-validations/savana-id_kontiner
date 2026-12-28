package master

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// How a revision was made (BoxRecord.Action).
const (
	ActionApply    = "apply"    // a manifest
	ActionChange   = "change"   // a patch, or a change by the master itself
	ActionRestart  = "restart"  // kt rollout restart
	ActionRollback = "rollback" // an earlier revision again
)

// origin says how a revision came to be; it is recorded with it.
type origin struct {
	action string
	from   int64 // the revision rolled back to
	// ifRevision, when not 0, is the only revision of the Box that may be
	// replaced. It is not recorded.
	ifRevision int64
	// ifNew: the Box must not exist yet.
	ifNew bool
}

// Revision is one entry of a Box's history. It says what changed by name
// only: a spec holds environment variables, files, and plugin settings,
// which do not belong in a list.
type Revision struct {
	Revision  int64     `json:"revision"`
	CreatedAt time.Time `json:"createdAt"`
	// Current marks the desired revision, LastSucceeded the last one whose
	// rollout succeeded.
	Current       bool `json:"current,omitempty"`
	LastSucceeded bool `json:"lastSucceeded,omitempty"`
	// Action is empty for a revision recorded before it was kept.
	Action string `json:"action,omitempty"`
	// RolledBackTo is the revision that a rollback restored.
	RolledBackTo int64 `json:"rolledBackTo,omitempty"`
	// Operation recorded the revision and rolled it out; Phase and Reason
	// are its result. They are empty when it is not known.
	Operation string           `json:"operation,omitempty"`
	Caller    string           `json:"caller,omitempty"`
	Phase     string           `json:"phase,omitempty"`
	Reason    string           `json:"reason,omitempty"`
	Changes   []RevisionChange `json:"changes"`
}

// RevisionChange is a member of the Box that differs from the revision
// before. Fields is empty for one that was added or removed, and for an
// object of a plugin kind.
type RevisionChange struct {
	Kind   string        `json:"kind"`
	Name   string        `json:"name"`
	Change string        `json:"change"` // added, removed, or changed
	Fields []FieldChange `json:"fields,omitempty"`
}

// FieldChange names a field of a spec, as in the manifest; those of a
// CronJob's job begin with "job.". The contents of the Configs and Secrets
// that a workload uses are configContents and secretContents. From and To
// are set for the image and the number of replicas only.
type FieldChange struct {
	Name string `json:"name"`
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// BoxRevisions returns up to limit revisions of a Box below before (0: from
// the current one), newest first. next is the before of the following page,
// 0 after the last one.
func (m *Master) BoxRevisions(box string, before int64, limit int) (revs []Revision, next int64, err error) {
	cur, err := m.GetBox(box)
	if err != nil {
		return nil, 0, err
	}
	top := cur.Revision
	if before > 0 {
		top = min(top, before-1)
	}
	// One more than asked for: a revision is compared with the one before.
	var recs []BoxRecord
	for n := top; n > 0 && len(recs) <= limit; n-- {
		rec, err := m.BoxRevision(box, n)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		recs = append(recs, rec)
	}
	revs, err = m.describe(cur, recs, limit)
	if err == nil && len(recs) > limit {
		next = recs[limit-1].Revision
	}
	return revs, next, err
}

// describe turns the first n of recs, newest first and each followed by the
// one before it, into history entries.
func (m *Master) describe(cur BoxRecord, recs []BoxRecord, n int) ([]Revision, error) {
	state, err := m.BoxState(cur.Name)
	if err != nil {
		return nil, err
	}
	shown := recs[:min(n, len(recs))]
	var bound map[string]operation.Operation
	if slices.ContainsFunc(shown, func(r BoxRecord) bool { return r.Operation == "" }) {
		if bound, err = m.recorders(); err != nil {
			return nil, err
		}
	}
	out := make([]Revision, 0, len(shown))
	for i, rec := range shown {
		var old manifest.Bundle
		if i+1 < len(recs) {
			old = recs[i+1].Bundle
		}
		r := Revision{Revision: rec.Revision, CreatedAt: rec.UpdatedAt, Current: rec.Revision == cur.Revision,
			LastSucceeded: rec.Revision == state.LastSucceededRevision, Action: rec.Action, RolledBackTo: rec.RolledBackTo,
			Changes: bundleChanges(&old, &rec.Bundle)}
		op, ok := bound[revRef(rec.Name, rec.Revision)]
		if rec.Operation != "" {
			switch op, err = m.Operations.Get(rec.Operation); {
			case err == nil:
				ok = true
			case !errors.Is(err, store.ErrNotFound):
				return nil, err
			}
		}
		if ok {
			r.Operation, r.Caller, r.Phase, r.Reason = op.ID, op.Caller, string(op.Phase), op.Reason
		}
		out = append(out, r)
	}
	return out, nil
}

// recorders finds, for revisions that do not name their operation, the
// first operation bound to each: later ones applied it again.
func (m *Master) recorders() (map[string]operation.Operation, error) {
	ops, err := m.Operations.List()
	if err != nil {
		return nil, err
	}
	out := map[string]operation.Operation{}
	for _, op := range ops {
		if first, ok := out[op.Ref]; op.Type == OpApplyBox && op.Ref != "" && (!ok || op.CreatedAt.Before(first.CreatedAt)) {
			out[op.Ref] = op
		}
	}
	return out, nil
}

// bundleChanges lists what differs between two revisions, by kind and name.
func bundleChanges(old, now *manifest.Bundle) []RevisionChange {
	out := []RevisionChange{}
	if !reflect.DeepEqual(old.APIAccess, now.APIAccess) {
		out = append(out, RevisionChange{Kind: "Box", Name: now.Box, Change: "changed", Fields: []FieldChange{{Name: "apiAccess"}}})
	}
	out = append(out, specChanges("Workload", old.Workloads, now.Workloads)...)
	out = append(out, specChanges("CronJob", old.CronJobs, now.CronJobs)...)
	out = append(out, specChanges("Service", old.Services, now.Services)...)
	out = append(out, specChanges("Ingress", old.Ingresses, now.Ingresses)...)
	out = append(out, specChanges("ExternalSecret", old.ExternalSecrets, now.ExternalSecrets)...)
	out = append(out, specChanges("ExternalConfig", old.ExternalConfigs, now.ExternalConfigs)...)
	volumes := func(b *manifest.Bundle) (l []manifest.Named[struct{}]) {
		for _, v := range b.Volumes {
			l = append(l, manifest.Named[struct{}]{Name: v})
		}
		return l
	}
	out = append(out, specChanges("Volume", volumes(old), volumes(now))...)
	// The spec of a plugin's object is the plugin's own: not even its
	// field names are shown.
	kinds := map[string]bool{}
	objects := func(b *manifest.Bundle, kind string) (l []manifest.Named[json.RawMessage]) {
		for _, o := range b.Objects {
			if o.Kind == kind {
				l = append(l, manifest.Named[json.RawMessage]{Name: o.Name, Spec: o.Spec})
			}
		}
		return l
	}
	for _, o := range slices.Concat(old.Objects, now.Objects) {
		if kinds[o.Kind] {
			continue
		}
		kinds[o.Kind] = true
		for _, c := range specChanges(o.Kind, objects(old, o.Kind), objects(now, o.Kind)) {
			c.Fields = nil
			out = append(out, c)
		}
	}
	return out
}

func specChanges[T any](kind string, old, now []manifest.Named[T]) []RevisionChange {
	var out []RevisionChange
	was := map[string]T{}
	for _, o := range old {
		was[o.Name] = o.Spec
	}
	for _, n := range now {
		o, ok := was[n.Name]
		delete(was, n.Name)
		if !ok {
			out = append(out, RevisionChange{Kind: kind, Name: n.Name, Change: "added"})
		} else if a, b := fieldsOf(o), fieldsOf(n.Spec); !reflect.DeepEqual(a, b) {
			out = append(out, RevisionChange{Kind: kind, Name: n.Name, Change: "changed", Fields: fieldChanges(a, b)})
		}
	}
	for _, o := range old {
		if _, gone := was[o.Name]; gone {
			out = append(out, RevisionChange{Kind: kind, Name: o.Name, Change: "removed"})
		}
	}
	return out
}

// resolved are the spec fields that the master fills in, never written in
// a manifest, by what they stand for.
var resolved = map[string]string{"configFiles": "configContents", "configEnv": "configContents", "secretVersions": "secretContents"}

// fieldsOf returns the top-level fields of a spec as its JSON has them,
// with those of a CronJob's job beside them.
func fieldsOf(spec any) map[string]any {
	raw, _ := json.Marshal(spec)
	var f map[string]any
	if json.Unmarshal(raw, &f) != nil {
		return map[string]any{"": string(raw)} // not an object
	}
	if job, ok := f["job"].(map[string]any); ok {
		delete(f, "job")
		for k, v := range job {
			f["job."+k] = v
		}
	}
	return f
}

func fieldChanges(old, now map[string]any) []FieldChange {
	names := map[string]FieldChange{}
	add := func(k string) {
		if reflect.DeepEqual(old[k], now[k]) {
			return
		}
		job, name := "", k
		if len(k) > 4 && k[:4] == "job." {
			job, name = k[:4], k[4:]
		}
		c := FieldChange{Name: k}
		if as, ok := resolved[name]; ok {
			c.Name = job + as
		}
		if name == "image" || name == "replicas" {
			c.From, c.To = scalar(old[k]), scalar(now[k])
		}
		names[c.Name] = c
	}
	for k := range old {
		add(k)
	}
	for k := range now {
		add(k)
	}
	var out []FieldChange
	for _, c := range names {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b FieldChange) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func scalar(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
