package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/volume"
)

const statefulBox = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: redis}
spec: {members: [{kind: Workload, name: redis}, {kind: Volume, name: redis-data}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: redis}
spec:
  image: registry.lab.example/redis:7
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
  volumes: [{name: redis-data, mountPath: /data}]
`

// kt volume create -> the worker creates and reports it -> a Box
// using it is placed there. Without the volume the apply cannot place.
func TestVolumeCreateThenStatefulApply(t *testing.T) {
	l := newLab(t)
	dir := t.TempDir()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	s := syncerFor(t, dir, newFakeExec(), &log)
	store := volume.NewStore(filepath.Join(dir, "volumes"), volume.DirSubvolumer{})
	s.Volumes = &LocalVolumes{Store: store, Node: "w1"}
	// A volume already on the worker (e.g. after a restart) is reported
	// without any request.
	if _, err := store.Create(context.Background(), "old", "w1"); err != nil {
		t.Fatal(err)
	}
	// A copy received by an unconfirmed move is not reported.
	if _, err := store.Create(context.Background(), "incoming", "w1"); err != nil {
		t.Fatal(err)
	}
	v, _ := store.Get("incoming")
	v.PendingMove = "op-1"
	raw, _ := json.Marshal(v)
	if err := os.WriteFile(filepath.Join(dir, "volumes", "incoming", "volume.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, _ := l.m.Nodes.Get("w1"); strings.Join(n.Volumes, ",") != "old" {
		t.Errorf("before any request: node volumes = %v, want old", n.Volumes)
	}
	if _, created, err := l.m.CreateVolume("redis-data", "w1", "ops/alice", time.Now()); err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !store.Exists("redis-data") || !strings.Contains(log.String(), "created volume redis-data") {
		t.Fatalf("worker did not create the volume: %s", log.String())
	}
	n, _ := l.m.Nodes.Get("w1")
	if strings.Join(n.Volumes, ",") != "old,redis-data" {
		t.Errorf("node volumes = %v, want old,redis-data (not the pending copy)", n.Volumes)
	}
	vols, _ := l.m.ListVolumes()
	if len(vols) != 2 || vols[1].Name != "redis-data" || vols[1].Status != "Ready" {
		t.Errorf("volumes: %+v", vols)
	}

	b, err := manifest.Parse(strings.NewReader(statefulBox))
	if err != nil {
		t.Fatal(err)
	}
	res, err := l.m.ApplyBox(b, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if phase := l.converge(res.Operation.ID, s); phase != "Succeeded" {
		o, _ := l.m.Operations.Get(res.Operation.ID)
		t.Fatalf("apply: %s %s", phase, o.Reason)
	}
}
