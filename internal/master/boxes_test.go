package master

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
)

func bundle(t *testing.T, image string) *manifest.Bundle {
	t.Helper()
	b, err := manifest.Parse(strings.NewReader(`apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: web}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: ` + image + `
  replicas: 2
  resources: {requests: {cpu: 100m, memory: 64Mi}}
`))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestApplyBoxRevisionsAndLock(t *testing.T) {
	m, _ := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	r1, err := m.ApplyBox(bundle(t, "registry.lab.example/web:1"), "k1", "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	if !r1.Changed || r1.Box.Revision != 1 || r1.Operation.Type != OpApplyBox || r1.Operation.Phase != operation.Pending {
		t.Fatalf("first apply: %+v", r1)
	}
	// Same key: the original operation, nothing new recorded.
	again, err := m.ApplyBox(bundle(t, "registry.lab.example/web:1"), "k1", "ops/alice")
	if err != nil || again.Operation.ID != r1.Operation.ID || again.Changed || again.Box.Revision != 1 {
		t.Fatalf("replay: %+v %v", again, err)
	}
	// A different apply while the first is in progress is refused.
	if _, err := m.ApplyBox(bundle(t, "registry.lab.example/web:2"), "k2", "ops/alice"); !errors.Is(err, operation.ErrTargetBusy) {
		t.Fatalf("concurrent apply: %v", err)
	}
	// Abort the pending one: the Box is free again.
	op, err := m.AbortOperation(r1.Operation.ID, "operator abort")
	if err != nil || op.Phase != operation.Aborted {
		t.Fatalf("abort: %+v %v", op, err)
	}
	if _, err := m.AbortOperation(r1.Operation.ID, "again"); !errors.Is(err, ErrNotAbortable) {
		t.Errorf("abort finished op: %v", err)
	}
	r2, err := m.ApplyBox(bundle(t, "registry.lab.example/web:2"), "k2", "ops/alice")
	if err != nil || !r2.Changed || r2.Box.Revision != 2 {
		t.Fatalf("second apply: %+v %v", r2, err)
	}
	m.AbortOperation(r2.Operation.ID, "x")
	// Identical content: no new revision, but an operation to converge.
	r3, err := m.ApplyBox(bundle(t, "registry.lab.example/web:2"), "k3", "ops/alice")
	if err != nil || r3.Changed || r3.Box.Revision != 2 || !strings.Contains(r3.Operation.Progress[0].Message, "no changes") {
		t.Fatalf("unchanged apply: %+v %v", r3, err)
	}
	// History keeps every revision for rollback.
	hist, _ := m.KV.List("boxrev/web/")
	if len(hist) != 2 {
		t.Errorf("history = %d revisions, want 2", len(hist))
	}
	// Survives a restart.
	m.Close()
	m2, _ := Bootstrap(m.DataDir)
	t.Cleanup(func() { m2.Close() })
	if rec, err := m2.GetBox("web"); err != nil || rec.Revision != 2 || rec.Bundle.Workloads[0].Spec.Image != "registry.lab.example/web:2" {
		t.Errorf("after restart: %+v %v", rec, err)
	}
}

func TestApplyIdempotencyBoundToPayloadAndCaller(t *testing.T) {
	m, _ := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	r1, err := m.ApplyBox(bundle(t, "registry.lab.example/web:1"), "k", "deployers/ci")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ApplyBox(bundle(t, "registry.lab.example/web:2"), "k", "deployers/ci"); !errors.Is(err, operation.ErrIdempotencyMismatch) {
		t.Errorf("same key, other bundle: %v", err)
	}
	// Another caller's identical key is not a replay of r1.
	if _, err := m.ApplyBox(bundle(t, "registry.lab.example/web:1"), "k", "deployers/other"); !errors.Is(err, operation.ErrTargetBusy) {
		t.Errorf("other caller replayed r1: %v", err)
	}
	if again, err := m.ApplyBox(bundle(t, "registry.lab.example/web:1"), "k", "deployers/ci"); err != nil || again.Operation.ID != r1.Operation.ID {
		t.Errorf("replay: %v", err)
	}
}

func TestApplyBindsRevisionToOperation(t *testing.T) {
	m, _ := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	r1, _ := m.ApplyBox(bundle(t, "registry.lab.example/web:1"), "", "c")
	m.AbortOperation(r1.Operation.ID, "x")
	m.ApplyBox(bundle(t, "registry.lab.example/web:2"), "", "c")
	op, _ := m.Operations.Get(r1.Operation.ID)
	rec, err := m.BoundRevision(op)
	if err != nil || rec.Revision != 1 || rec.Bundle.Workloads[0].Spec.Image != "registry.lab.example/web:1" {
		t.Errorf("bound revision after a later apply: %+v %v", rec.Revision, err)
	}
}

func TestApplyRecoversFromPartialWrites(t *testing.T) {
	m, _ := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	// Crash after the history write of revision 1, before the Box record.
	m.KV.Put(boxRevKey("web", 1), []byte(`{"name":"web","revision":1,"digest":"orphan"}`), 0)
	r, err := m.ApplyBox(bundle(t, "registry.lab.example/web:1"), "", "c")
	if err != nil || r.Box.Revision != 2 {
		t.Fatalf("orphan history blocked apply: %+v %v", r.Box.Revision, err)
	}
	m.AbortOperation(r.Operation.ID, "x")

	// Crash right after the operation was created: a retry with the same key
	// finishes the recording.
	b := bundle(t, "registry.lab.example/web:3")
	sum, _, _ := digest(b)
	half, _ := m.Operations.CreateRequest(operation.Request{Type: OpApplyBox, Target: boxTarget("web"), IdempotencyKey: "k", Fingerprint: sum, Caller: "c"})
	done, err := m.ApplyBox(b, "k", "c")
	if err != nil || done.Operation.ID != half.ID || done.Box.Revision != 3 || done.Operation.Ref != "web@3" {
		t.Fatalf("retry after crash: %+v %v", done, err)
	}

	// Without a retry the controller fails the unbound operation after grace.
	m.AbortOperation(done.Operation.ID, "x")
	stuck, _ := m.Operations.CreateRequest(operation.Request{Type: OpApplyBox, Target: boxTarget("web")})
	m.Reconcile(time.Now())
	if op, _ := m.Operations.Get(stuck.ID); op.Phase != operation.Pending {
		t.Errorf("failed within grace: %s", op.Phase)
	}
	m.Reconcile(time.Now().Add(UnboundGrace + time.Second))
	if op, _ := m.Operations.Get(stuck.ID); op.Phase != operation.Failed || !strings.Contains(op.Reason, "never recorded") {
		t.Errorf("unbound op: %s %q", op.Phase, op.Reason)
	}
}

func TestOfflineCommandsWhileServing(t *testing.T) {
	dir := t.TempDir()
	m, err := Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.Nodes.Register(cluster.Node{Name: "w1"})
	// Identities and tokens can be issued while the master holds the state.
	a, err := OpenAuthority(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CA.IssueClient("ci", "kontiner:deployers"); err != nil {
		t.Error(err)
	}
	tok, err := a.IssueEnrollmentToken(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Tokens.Redeem(tok, "w2"); err != nil {
		t.Errorf("token issued offline not visible to the running master: %v", err)
	}
	var buf bytes.Buffer
	if err := Backup(dir, &buf); err != nil || buf.Len() == 0 {
		t.Fatalf("backup while serving: %v", err)
	}
	if _, err := Restore(dir, bytes.NewReader(buf.Bytes())); err == nil {
		t.Error("restore while serving succeeded")
	}
	if _, err := OpenAuthority(t.TempDir()); err == nil {
		t.Error("authority without init")
	}
}
