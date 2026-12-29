package master

import (
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
)

// The manifest of an autoscaled Box has the replicas that were asked for, so
// applying it unchanged changes nothing and keeps the autoscaler's number.
func TestManifestKeepsDeclaredReplicas(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	b, err := manifest.Parse(strings.NewReader(`apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 2
  resources: {requests: {cpu: 100m, memory: 64Mi}}
  scaling: {mode: horizontal, minReplicas: 1, maxReplicas: 9}
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ApplyBox(b, "", "alice"); err != nil {
		t.Fatal(err)
	}
	rec, rev, err := m.getBox("shop")
	if err != nil {
		t.Fatal(err)
	}
	rec.Bundle.Workloads[0].Spec.Replicas = 5
	if rec.Digest, _, err = digest(&rec.Bundle); err != nil {
		t.Fatal(err)
	}
	rec.Revision++
	if err := m.recordRevision(rec, rev); err != nil {
		t.Fatal(err)
	}
	out, err := m.Manifest("shop")
	if err != nil || out.Revision != rec.Revision || !strings.Contains(out.Manifest, "replicas: 2\n") {
		t.Fatalf("%+v %v", out, err)
	}
	again, err := manifest.Parse(strings.NewReader(out.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := m.PreviewApply(again); err != nil || p.Changed || len(p.Changes) != 0 {
		t.Errorf("%+v %v", p, err)
	}
	if now, err := m.GetBox("shop"); err != nil || now.Bundle.Workloads[0].Spec.Replicas != 5 {
		t.Errorf("reading it changed the Box: %+v %v", now.Bundle.Workloads, err)
	}
}
