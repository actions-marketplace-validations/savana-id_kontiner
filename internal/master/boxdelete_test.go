package master

import (
	"errors"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

func withIngress(doc string) string {
	return strings.Replace(doc, "{kind: Service, name: web}]", "{kind: Service, name: web}, {kind: Ingress, name: web}]", 1) +
		"---\napiVersion: kontiner.io/v1alpha1\nkind: Ingress\nmetadata: {name: web}\nspec: {host: shop.lab.example, path: /, service: web, tlsRef: kv/ingress/shop}\n"
}

func (l *lab) boxInstances(box string) int {
	all, _, _ := l.m.assignments()
	n := 0
	for _, a := range all {
		if a.Box == box {
			n++
		}
	}
	return n
}

func (l *lab) liveInstances(box string) int {
	all, _, _ := l.m.assignments()
	n := 0
	for _, a := range all {
		if a.Box == box && !a.Stop {
			n++
		}
	}
	return n
}

// Routes go first: instances keep running until the ingress applied the
// table without the Box; then they stop, are collected, and the delete
// succeeds. Applying the Box again continues its revisions.
func TestDeleteBoxRoutesFirstThenInstances(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	if op := l.until(l.applyDoc(withIngress(shop("1", 2, ""))).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	l.ingress = false // the ingress has not applied anything new yet
	op, err := l.m.DeleteBox("shop", "", "ops/alice")
	if err != nil || op.Phase != operation.Running {
		t.Fatalf("delete: %+v %v", op, err)
	}
	if _, err := l.m.GetBox("shop"); !errors.Is(err, store.ErrNotFound) {
		t.Error("desired state kept")
	}
	if bs, _ := l.m.ListBoxes(); len(bs) != 0 {
		t.Errorf("still listed: %+v", bs)
	}
	for i := 0; i < 4; i++ {
		l.step()
	}
	c, _ := l.m.IngressConfig()
	for _, r := range c.Routes {
		if r.Box == "shop" {
			t.Errorf("route kept: %+v", r)
		}
	}
	if n := l.liveInstances("shop"); n != 2 {
		t.Errorf("%d instances left before the ingress dropped the routes, want 2", n)
	}
	if got, _ := l.m.Operations.Get(op.ID); got.Phase != operation.Running || !strings.Contains(got.Progress[len(got.Progress)-1].Message, "waiting for the ingress") {
		t.Errorf("progress: %+v", got.Progress)
	}
	// Neither an apply nor an abort can cut in.
	b, _ := manifest.Parse(strings.NewReader(shop("2", 1, "")))
	if _, err := l.m.ApplyBox(b, "", "ops/ci"); !errors.Is(err, operation.ErrTargetBusy) {
		t.Errorf("apply during delete: %v", err)
	}
	if _, err := l.m.AbortOperation(op.ID, "x"); !errors.Is(err, ErrDeleteNotAbortable) {
		t.Errorf("abort: %v", err)
	}

	l.ingress = true
	done := l.until(op.ID, nil)
	if done.Phase != operation.Succeeded || !strings.Contains(done.Reason, "volumes are kept") {
		t.Fatalf("delete: %s %s", done.Phase, done.Reason)
	}
	if n := l.boxInstances("shop"); n != 0 {
		t.Errorf("%d assignments left", n)
	}
	if st, _ := l.m.BoxState("shop"); st.LastSucceededRevision != 0 {
		t.Errorf("last good kept: %+v", st)
	}
	re := l.until(l.applyDoc(shop("3", 1, "")).ID, nil)
	if rec, _ := l.m.GetBox("shop"); re.Phase != operation.Succeeded || rec.Revision != 2 {
		t.Errorf("re-apply: %s revision %d, want 2", re.Phase, rec.Revision)
	}
}

// A stateful Box is deleted only once the worker confirmed the volume
// unmounted; the volume itself is not touched.
func TestDeleteStatefulBoxWaitsForUnmount(t *testing.T) {
	l := newLab(t, node("a", 4000, "data"))
	if op := l.until(l.applyDoc(statefulDoc("1")).ID, l.single); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	box := "db"
	l.unmount = false
	op, err := l.m.DeleteBox(box, "", "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		l.step()
	}
	if got, _ := l.m.Operations.Get(op.ID); got.Phase != operation.Running || l.boxInstances(box) != 1 {
		t.Fatalf("finished without unmount: %s, %d left", got.Phase, l.boxInstances(box))
	}
	l.unmount = true
	if done := l.until(op.ID, nil); done.Phase != operation.Succeeded {
		t.Fatalf("%s %s", done.Phase, done.Reason)
	}
	if n, _ := l.m.Nodes.Get("a"); !n.HasVolume("data") {
		t.Error("volume dropped from the node")
	}
}

func TestDeleteBoxUnknownAndRetry(t *testing.T) {
	l := newLab(t, node("a", 4000))
	if _, err := l.m.DeleteBox("nope", "", "ops/alice"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown box: %v", err)
	}
	l.until(l.applyDoc(shop("1", 1, "")).ID, nil)
	op, err := l.m.DeleteBox("shop", "k1", "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	l.until(op.ID, nil)
	// A retry with the same key after the Box is gone returns the delete.
	again, err := l.m.DeleteBox("shop", "k1", "ops/alice")
	if err != nil || again.ID != op.ID || again.Phase != operation.Succeeded {
		t.Errorf("retry: %+v %v", again, err)
	}
}

// The master died after creating the delete operation: the controller
// carries it out from Pending.
func TestDeleteBoxResumesAfterCrash(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.applyDoc(shop("1", 1, "")).ID, nil)
	op, err := l.m.Operations.CreateRequest(operation.Request{Type: OpDeleteBox, Target: boxTarget("shop"), Fingerprint: "delete"})
	if err != nil {
		t.Fatal(err)
	}
	if done := l.until(op.ID, nil); done.Phase != operation.Succeeded {
		t.Fatalf("%s %s", done.Phase, done.Reason)
	}
	if _, err := l.m.GetBox("shop"); !errors.Is(err, store.ErrNotFound) || l.boxInstances("shop") != 0 {
		t.Errorf("not deleted: %v, %d left", err, l.boxInstances("shop"))
	}
}
