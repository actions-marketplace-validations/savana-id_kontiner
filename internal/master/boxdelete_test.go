package master

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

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

// Only the revision that the caller saw is deleted; anything else stays as it
// is, without an operation that would look like the Box's last one.
func TestDeleteBoxAt(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.applyDoc(shop("1", 1, "")).ID, nil)
	last := l.until(l.applyDoc(shop("2", 1, "")).ID, nil)
	untouched := func(revision int64) {
		t.Helper()
		if rec, err := l.m.GetBox("shop"); err != nil || rec.Revision != revision || l.liveInstances("shop") != 1 {
			t.Fatalf("the Box: revision %d, want %d, %d instances, %v", rec.Revision, revision, l.liveInstances("shop"), err)
		}
		if bs, _ := l.m.ListBoxes(); len(bs) != 1 || bs[0].LastOperation != last.ID {
			t.Errorf("last operation: %+v", bs)
		}
	}
	for _, at := range []int64{1, 3, 0, -1} {
		for _, key := range []string{"", "k"} {
			if op, err := l.m.DeleteBoxAt("shop", at, key, "ops/alice"); !errors.Is(err, ErrStaleRevision) || op.ID != "" {
				t.Errorf("at %d: %+v %v", at, op, err)
			}
			untouched(2)
		}
	}
	if _, err := l.m.DeleteBoxAt("nope", 1, "", "ops/alice"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown box: %v", err)
	}
	op, err := l.m.DeleteBoxAt("shop", 2, "k1", "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	if done := l.until(op.ID, nil); done.Phase != operation.Succeeded || l.boxInstances("shop") != 0 {
		t.Fatalf("%s %s, %d instances", done.Phase, done.Reason, l.boxInstances("shop"))
	}
	retry := func() {
		t.Helper()
		if again, err := l.m.DeleteBoxAt("shop", 2, "k1", "ops/alice"); err != nil || again.ID != op.ID || again.Phase != operation.Succeeded {
			t.Errorf("retry: %+v %v", again, err)
		}
	}
	retry()
	// Made again with the same contents, it is another Box: the caller of the
	// first delete gets its answer, and a second one deletes nothing.
	last = l.until(l.applyDoc(shop("2", 1, "")).ID, nil)
	untouched(3)
	retry()
	if _, err := l.m.DeleteBoxAt("shop", 2, "k2", "ops/bob"); !errors.Is(err, ErrStaleRevision) {
		t.Errorf("a Box made again: %v", err)
	}
	if _, err := l.m.DeleteBoxAt("shop", 3, "k1", "ops/alice"); !errors.Is(err, operation.ErrIdempotencyMismatch) {
		t.Errorf("the key of another delete: %v", err)
	}
	if _, err := l.m.DeleteBox("shop", "k1", "ops/alice"); !errors.Is(err, operation.ErrIdempotencyMismatch) {
		t.Errorf("the key of a conditional delete: %v", err)
	}
	untouched(3)
}

// The Box changed between the check and the operation, or the master died in
// between: whoever begins the delete looks at the revision again.
func TestDeleteBoxAtBegunLate(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.applyDoc(shop("1", 1, "")).ID, nil)
	l.until(l.applyDoc(shop("2", 1, "")).ID, nil)
	{
		op, err := l.m.Operations.CreateRequest(operation.Request{Type: OpDeleteBox, Target: boxTarget("shop"), IdempotencyKey: "k", Fingerprint: "delete at 1", Caller: "ops/alice"})
		if err != nil {
			t.Fatal(err)
		}
		done := l.until(op.ID, nil)
		if done.Phase != operation.Failed || !strings.Contains(done.Reason, "it is at revision 2, not 1") || l.liveInstances("shop") != 1 {
			t.Errorf("%s %s, %d instances", done.Phase, done.Reason, l.liveInstances("shop"))
		}
		// The caller learns it too, not that a delete was accepted.
		if _, err := l.m.DeleteBoxAt("shop", 1, "k", "ops/alice"); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("retry: %v", err)
		}
	}
	op, err := l.m.Operations.CreateRequest(operation.Request{Type: OpDeleteBox, Target: boxTarget("shop"), Fingerprint: "delete at 2"})
	if err != nil {
		t.Fatal(err)
	}
	if done := l.until(op.ID, nil); done.Phase != operation.Succeeded || l.boxInstances("shop") != 0 {
		t.Errorf("%s %s", done.Phase, done.Reason)
	}
}

// Of a change and a delete at the same time, a delete that is accepted never
// takes a change with it that its caller did not see.
func TestDeleteBoxAtRacesWithChanges(t *testing.T) {
	deleted, changed := 0, 0
	for i := range 12 {
		l := newLab(t, node("a", 4000))
		l.until(l.applyDoc(shop("1", 1, "")).ID, nil)
		b, err := manifest.Parse(strings.NewReader(shop("2", 1, "")))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var applyErr, deleteErr error
		var applied ApplyResult
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(i%5) * 50 * time.Microsecond)
			applied, applyErr = l.m.ApplyBox(b, "", "ops/ci")
		}()
		go func() { defer wg.Done(); <-start; _, deleteErr = l.m.DeleteBoxAt("shop", 1, "", "ops/alice") }()
		close(start)
		wg.Wait()
		if deleteErr == nil {
			deleted++
			// An apply afterwards would be busy, or make the Box again.
			if applyErr == nil {
				t.Fatalf("both: the apply recorded revision %d", applied.Box.Revision)
			}
			continue
		}
		if !errors.Is(deleteErr, ErrStaleRevision) && !errors.Is(deleteErr, operation.ErrTargetBusy) {
			t.Fatal(deleteErr)
		}
		if rec, err := l.m.GetBox("shop"); err != nil || applyErr == nil && rec.Revision != 2 {
			t.Fatalf("not deleted, but: %+v %v", rec.Revision, err)
		}
		changed++
	}
	t.Logf("%d deleted, %d refused", deleted, changed)
}

// describe explains a failed apply: why it failed, which member, what the
// worker reported, and the history that led there.
func TestBoxStatusExplainsFailure(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.applyDoc(shop("1", 1, "")).ID, nil)
	l.behave["bad"] = "fail"
	failed := l.until(l.applyDoc(shop("bad", 1, "")).ID, nil)
	if failed.Phase != operation.Failed {
		t.Fatalf("apply: %s", failed.Phase)
	}
	st, err := l.m.GetBoxStatus("shop")
	if err != nil {
		t.Fatal(err)
	}
	if st.LastOperation != failed.ID || st.LastOperationReason == "" || st.LastOperationReason != failed.Reason {
		t.Errorf("reason: %q, op reason %q", st.LastOperationReason, failed.Reason)
	}
	// The failed instance is already gone; the worker's reason survives in
	// the member.
	var wl bool
	for _, m := range st.Members {
		if m.Kind == "Workload" && m.Phase == string(operation.Failed) && strings.Contains(m.Reason, "exit code 1") {
			wl = true
		}
	}
	if !wl {
		t.Errorf("members: %+v", st.Members)
	}
	// Both applies appear, oldest first, ending with the failure.
	var started int
	for i, e := range st.Events {
		if strings.HasPrefix(e.Message, "apply-box started by ops/ci") {
			started++
		}
		if i > 0 && e.Time.Before(st.Events[i-1].Time) {
			t.Errorf("events out of order: %+v", st.Events)
		}
	}
	lastEv := st.Events[len(st.Events)-1]
	if started != 2 || lastEv.Operation != failed.ID || !strings.HasPrefix(lastEv.Message, "Failed: ") {
		t.Errorf("events: %+v", st.Events)
	}
}
