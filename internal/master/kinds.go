package master

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/schema"
	"github.com/savana-id/kontiner/internal/store"
)

// A plugin kind is a document type a plugin registers: its objects are
// listed as Box members and applied with the Box like any member, and the
// plugin that owns the kind lists and watches them in every Box and reports
// each one's status. Kontiner stores and validates them; it does not act on
// them.
//
// Keys:
//
//	kinds/KIND                    KindDef
//	objver/KIND                   bumped whenever an object of KIND changes;
//	                              its store revision is the kind's version
//	objstatus/KIND/BOX/NAME       ObjectStatus, written by the owner

// KindDef is a registered plugin kind.
type KindDef struct {
	Kind    string `json:"kind"`    // e.g. Backup
	Group   string `json:"group"`   // e.g. backup.example.io
	Version string `json:"version"` // e.g. v1
	// Owner is the plugin Box whose instances may read, watch, and report
	// status of the kind's objects.
	Owner string `json:"owner"`
	// Schema is the JSON Schema (internal/schema subset) of an object's
	// spec; empty accepts any mapping.
	Schema    json.RawMessage `json:"schema,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// APIVersion is GROUP/VERSION, as objects of the kind must give it.
func (k KindDef) APIVersion() string { return k.Group + "/" + k.Version }

// Errors of the kind registry.
var (
	ErrInvalidKind = errors.New("invalid kind")
	// ErrKindInUse: objects of the kind exist, or another plugin owns it.
	ErrKindInUse = errors.New("kind is in use")
)

// MaxStatus bounds one object's status (JSON).
const MaxStatus = 16 << 10

func kindKey(kind string) string         { return "kinds/" + kind }
func objVerKey(kind string) string       { return "objver/" + kind }
func objStatusPrefix(kind string) string { return "objstatus/" + kind + "/" }
func objStatusKey(kind, box, name string) string {
	return objStatusPrefix(kind) + box + "/" + name
}

// RegisterKind creates or updates a plugin kind. An update keeps the owner
// and group (a different one is ErrKindInUse) and must accept every
// existing object of the kind under the new version and schema.
func (m *Master) RegisterKind(def KindDef, now time.Time) (KindDef, error) {
	switch {
	case !manifest.ValidKind(def.Kind):
		return KindDef{}, fmt.Errorf("%w: kind %q must start with an uppercase letter, use A-Z, a-z, 0-9, and not be a built-in kind", ErrInvalidKind, def.Kind)
	case !manifest.ValidGroup(def.Group):
		return KindDef{}, fmt.Errorf("%w: group %q must be a DNS name with a dot, outside kontiner.io", ErrInvalidKind, def.Group)
	case !manifest.ValidVersion(def.Version):
		return KindDef{}, fmt.Errorf("%w: version %q must look like v1, v1alpha1, or v2beta1", ErrInvalidKind, def.Version)
	case !PluginBox(def.Owner) || !manifest.ValidName(def.Owner):
		return KindDef{}, fmt.Errorf("%w: owner %q must be a plugin Box (plugin-...)", ErrInvalidKind, def.Owner)
	case len(def.Schema) > manifest.MaxObjectSpec:
		return KindDef{}, fmt.Errorf("%w: schema larger than %d bytes", ErrInvalidKind, manifest.MaxObjectSpec)
	}
	sc, err := schema.Compile(def.Schema)
	if err != nil {
		return KindDef{}, fmt.Errorf("%w: %v", ErrInvalidKind, err)
	}
	if len(bytes.TrimSpace(def.Schema)) == 0 {
		def.Schema = nil
	}
	for {
		it, err := m.KV.Get(kindKey(def.Kind))
		var rev int64
		switch {
		case errors.Is(err, store.ErrNotFound):
			def.CreatedAt = now.UTC()
		case err != nil:
			return KindDef{}, err
		default:
			var cur KindDef
			if err := json.Unmarshal(it.Value, &cur); err != nil {
				return KindDef{}, err
			}
			if cur.Owner != def.Owner || cur.Group != def.Group {
				return KindDef{}, fmt.Errorf("%w: kind %s is registered by %s as %s", ErrKindInUse, def.Kind, cur.Owner, cur.Group)
			}
			def.CreatedAt, rev = cur.CreatedAt, it.Revision
			objs, err := m.objectsOf(def.Kind)
			if err != nil {
				return KindDef{}, err
			}
			var problems []string
			for _, o := range objs {
				at := fmt.Sprintf("Box %s: %s %q", o.Box, o.Kind, o.Name)
				if o.APIVersion != def.APIVersion() {
					problems = append(problems, fmt.Sprintf("%s: apiVersion is %s, the kind would need %s", at, o.APIVersion, def.APIVersion()))
				}
				for _, p := range sc.Validate(o.Spec, "spec") {
					problems = append(problems, at+": "+p)
				}
			}
			if len(problems) > 0 {
				return KindDef{}, fmt.Errorf("%w: existing objects do not fit the new definition: %v", ErrKindInUse, problems)
			}
		}
		def.UpdatedAt = now.UTC()
		raw, _ := json.Marshal(def)
		if _, err := m.KV.Put(kindKey(def.Kind), raw, rev); errors.Is(err, store.ErrConflict) {
			continue
		} else if err != nil {
			return KindDef{}, err
		}
		// A version above 0 from the start (0 asks a watch to return at
		// once), and watchers re-read the objects under the new definition.
		return def, m.objectsChanged([]string{def.Kind})
	}
}

// GetKind returns a registered kind (store.ErrNotFound if it is not).
func (m *Master) GetKind(kind string) (KindDef, error) {
	if !manifest.ValidKind(kind) {
		return KindDef{}, fmt.Errorf("kind %q: %w", kind, store.ErrNotFound)
	}
	it, err := m.KV.Get(kindKey(kind))
	if err != nil {
		return KindDef{}, fmt.Errorf("kind %s: %w", kind, err)
	}
	var def KindDef
	err = json.Unmarshal(it.Value, &def)
	return def, err
}

// ListKinds returns every registered kind, by name.
func (m *Master) ListKinds() ([]KindDef, error) {
	items, err := m.KV.List("kinds/")
	if err != nil {
		return nil, err
	}
	out := make([]KindDef, 0, len(items))
	for _, it := range items {
		var def KindDef
		if err := json.Unmarshal(it.Value, &def); err != nil {
			return nil, err
		}
		out = append(out, def)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out, nil
}

// DeleteKind removes a kind no object uses.
func (m *Master) DeleteKind(kind string) error {
	if _, err := m.GetKind(kind); err != nil {
		return err
	}
	objs, err := m.objectsOf(kind)
	if err != nil {
		return err
	}
	if len(objs) > 0 {
		return fmt.Errorf("%w: %d object(s) of kind %s exist, first in Box %s", ErrKindInUse, len(objs), kind, objs[0].Box)
	}
	if err := m.KV.Delete(kindKey(kind), -1); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := m.KV.Delete(objVerKey(kind), -1); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return m.deletePrefix(objStatusPrefix(kind))
}

// CheckObjects checks a bundle's plugin objects against the registered
// kinds. It returns a *manifest.Error listing every problem.
func (m *Master) CheckObjects(b *manifest.Bundle) error {
	if err := m.checkAgentNames(b); err != nil {
		return err
	}
	var problems []string
	compiled := map[string]*schema.Schema{}
	for _, o := range b.Objects {
		at := fmt.Sprintf("%s %q", o.Kind, o.Name)
		def, err := m.GetKind(o.Kind)
		if errors.Is(err, store.ErrNotFound) {
			problems = append(problems, at+": kind "+o.Kind+" is not registered (install the plugin that provides it)")
			continue
		}
		if err != nil {
			return err
		}
		if o.APIVersion != def.APIVersion() {
			problems = append(problems, fmt.Sprintf("%s: apiVersion must be %s", at, def.APIVersion()))
			continue
		}
		sc, ok := compiled[o.Kind]
		if !ok {
			if sc, err = schema.Compile(def.Schema); err != nil {
				return err
			}
			compiled[o.Kind] = sc
		}
		for _, p := range sc.Validate(o.Spec, "spec") {
			problems = append(problems, at+": "+p)
		}
	}
	if len(problems) > 0 {
		return &manifest.Error{Problems: problems}
	}
	return nil
}

// ObjectStatus is what the owning plugin reports for one object.
type ObjectStatus struct {
	Status json.RawMessage `json:"status"`
	// ObservedRevision is the Box revision whose spec the status is about.
	ObservedRevision int64     `json:"observedRevision"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// ObjectItem is one object of a kind, with its Box and status.
type ObjectItem struct {
	Box        string          `json:"box"`
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	APIVersion string          `json:"apiVersion"`
	Spec       json.RawMessage `json:"spec"`
	// Revision is the Box revision the spec comes from.
	Revision int64         `json:"revision"`
	Status   *ObjectStatus `json:"status,omitempty"`
}

// ObjectList is every object of a kind at Version.
type ObjectList struct {
	Kind string `json:"kind"`
	// Version changes whenever an object of the kind is added, changed, or
	// removed; pass it as since to WatchObjects. A status report does not
	// change it.
	Version int64        `json:"version"`
	Items   []ObjectItem `json:"items"`
	// Changed is false when a watch ended at its deadline with nothing new.
	Changed bool `json:"changed"`
}

// objectsOf lists the objects of kind in every Box, without status.
func (m *Master) objectsOf(kind string) ([]ObjectItem, error) {
	items, err := m.KV.List("boxes/")
	if err != nil {
		return nil, err
	}
	var out []ObjectItem
	for _, it := range items {
		var rec BoxRecord
		if err := json.Unmarshal(it.Value, &rec); err != nil {
			return nil, err
		}
		for _, o := range rec.Bundle.Objects {
			if o.Kind == kind {
				out = append(out, ObjectItem{Box: rec.Name, Name: o.Name, Kind: o.Kind, APIVersion: o.APIVersion, Spec: o.Spec, Revision: rec.Revision})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Box != out[j].Box {
			return out[i].Box < out[j].Box
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (m *Master) objectVersion(kind string) (int64, error) {
	it, err := m.KV.Get(objVerKey(kind))
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil
	}
	return it.Revision, err
}

// ListObjects returns every object of a registered kind with its status.
// boxes, when not nil, keeps only objects in those Boxes.
func (m *Master) ListObjects(kind string, boxes func(string) bool) (ObjectList, error) {
	if _, err := m.GetKind(kind); err != nil {
		return ObjectList{}, err
	}
	// The version is read first: a change after it shows up in the next
	// watch at the latest.
	ver, err := m.objectVersion(kind)
	if err != nil {
		return ObjectList{}, err
	}
	all, err := m.objectsOf(kind)
	if err != nil {
		return ObjectList{}, err
	}
	statuses, err := m.KV.List(objStatusPrefix(kind))
	if err != nil {
		return ObjectList{}, err
	}
	list := ObjectList{Kind: kind, Version: ver, Items: []ObjectItem{}, Changed: true}
	for _, o := range all {
		if boxes != nil && !boxes(o.Box) {
			continue
		}
		if it, ok := statuses[objStatusKey(kind, o.Box, o.Name)]; ok {
			var st ObjectStatus
			if json.Unmarshal(it.Value, &st) == nil {
				o.Status = &st
			}
		}
		list.Items = append(list.Items, o)
	}
	return list, nil
}

// WatchObjects waits until the kind's version differs from since (or at
// most wait), then returns the full list. A since of 0 returns at once;
// a registered kind's version is never 0.
// The list is level-based: the caller compares it with what it acted on,
// so a missed or merged change is never lost, and a list after the
// deadline (Changed false) doubles as a periodic resync.
func (m *Master) WatchObjects(ctx context.Context, kind string, since int64, wait time.Duration, boxes func(string) bool) (ObjectList, error) {
	if _, err := m.GetKind(kind); err != nil {
		return ObjectList{}, err
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		ch := m.objWatch.wait()
		ver, err := m.objectVersion(kind)
		if err != nil {
			return ObjectList{}, err
		}
		if since == 0 || ver != since {
			return m.ListObjects(kind, boxes)
		}
		select {
		case <-ch:
		case <-deadline.C:
			list, err := m.ListObjects(kind, boxes)
			list.Changed = list.Version != since
			return list, err
		case <-ctx.Done():
			return ObjectList{}, ctx.Err()
		}
	}
}

// SetObjectStatus records the owner's status of one object, which must
// exist. status must be a JSON object.
func (m *Master) SetObjectStatus(kind, box, name string, status json.RawMessage, observed int64, now time.Time) error {
	if len(status) > MaxStatus {
		return fmt.Errorf("%w: status larger than %d bytes", ErrInvalidKind, MaxStatus)
	}
	var probe map[string]any
	if json.Unmarshal(status, &probe) != nil {
		return fmt.Errorf("%w: status must be a JSON object", ErrInvalidKind)
	}
	rec, err := m.GetBox(box)
	if err != nil {
		return err
	}
	found := false
	for _, o := range rec.Bundle.Objects {
		found = found || o.Kind == kind && o.Name == name
	}
	if !found {
		return fmt.Errorf("Box %s has no %s %s: %w", box, kind, name, store.ErrNotFound)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, status); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidKind, err)
	}
	raw, _ := json.Marshal(ObjectStatus{Status: buf.Bytes(), ObservedRevision: observed, UpdatedAt: now.UTC()})
	_, err = m.KV.Put(objStatusKey(kind, box, name), raw, -1)
	return err
}

// objectKinds returns the kinds whose objects differ between two bundles.
func objectKinds(old, cur *manifest.Bundle) []string {
	index := func(b *manifest.Bundle) map[string]manifest.Object {
		out := map[string]manifest.Object{}
		if b != nil {
			for _, o := range b.Objects {
				out[o.Kind+"/"+o.Name] = o
			}
		}
		return out
	}
	was, now := index(old), index(cur)
	kinds := map[string]bool{}
	for k, o := range was {
		n, ok := now[k]
		if !ok || n.APIVersion != o.APIVersion || !bytes.Equal(n.Spec, o.Spec) {
			kinds[o.Kind] = true
		}
	}
	for k, o := range now {
		if _, ok := was[k]; !ok {
			kinds[o.Kind] = true
		}
	}
	out := make([]string, 0, len(kinds))
	for k := range kinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// objectsChanged bumps the version of each kind and wakes the watchers. A
// failure is returned, but watchers still see the change at their next
// deadline: every watch reply is a full list.
func (m *Master) objectsChanged(kinds []string) error {
	var errs []error
	for _, k := range kinds {
		if _, err := m.KV.Put(objVerKey(k), []byte(time.Now().UTC().Format(time.RFC3339Nano)), -1); err != nil {
			errs = append(errs, err)
		}
	}
	if len(kinds) > 0 {
		m.objWatch.broadcast()
	}
	return errors.Join(errs...)
}

// dropRemovedStatuses removes the statuses of objects cur no longer has.
func (m *Master) dropRemovedStatuses(box string, old, cur *manifest.Bundle) error {
	keep := map[string]bool{}
	for _, o := range cur.Objects {
		keep[o.Kind+"/"+o.Name] = true
	}
	var errs []error
	for _, o := range old.Objects {
		if !keep[o.Kind+"/"+o.Name] {
			if err := m.KV.Delete(objStatusKey(o.Kind, box, o.Name), -1); err != nil && !errors.Is(err, store.ErrNotFound) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// dropObjectStatuses removes the statuses of a deleted Box's objects.
func (m *Master) dropObjectStatuses(box string, kinds []string) error {
	var errs []error
	for _, k := range kinds {
		errs = append(errs, m.deletePrefix(objStatusPrefix(k)+box+"/"))
	}
	return errors.Join(errs...)
}

func (m *Master) deletePrefix(prefix string) error {
	items, err := m.KV.List(prefix)
	if err != nil {
		return err
	}
	for k := range items {
		if err := m.KV.Delete(k, -1); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// notifier wakes every waiter at once: wait returns a channel that is
// closed at the next broadcast.
type notifier struct {
	mu sync.Mutex
	ch chan struct{}
}

func (n *notifier) wait() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = make(chan struct{})
	}
	return n.ch
}

func (n *notifier) broadcast() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch != nil {
		close(n.ch)
		n.ch = nil
	}
}
