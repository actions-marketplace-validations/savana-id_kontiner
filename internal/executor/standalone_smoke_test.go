package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/standalone"
)

// TestStandaloneSmoke is the KON-1.2 acceptance on a real worker: without a
// master, a Box manifest in the boxes directory runs as an OCI container
// (image by tag through the registry, real runc), becomes ready, keeps its
// volume data across a spec change, and is stopped when the file is
// removed. Same requirements as TestRuncSmoke.
func TestStandaloneSmoke(t *testing.T) {
	env := newSmokeEnv(t)
	boxes := filepath.Join(env.dir, "boxes")
	if err := os.MkdirAll(boxes, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &standalone.Controller{Dir: boxes, Exec: env.e, Node: "smoke", Interval: 200 * time.Millisecond, Log: env.log}
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	write := func(memory string) {
		if err := os.WriteFile(filepath.Join(boxes, "smoke.yaml"), []byte(smokeBox(env.host, memory)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	readyOne := func(not string) string {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			for _, st := range env.e.Instances() {
				if st.InstanceID != not && st.Phase == instance.PhaseReady {
					return st.InstanceID
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("no ready instance; log:\n%s", env.log.String())
		return ""
	}

	write("64Mi")
	first := readyOne("")
	if !strings.HasPrefix(first, "smoke-app-") {
		t.Errorf("instance id %q", first)
	}
	// A spec change replaces the instance: old one first (single writer),
	// and the new one sees the data written by the first.
	write("96Mi")
	second := readyOne(first)
	logs := tailLogs(env.dir, second)
	if !strings.Contains(logs, "check starts=2") {
		t.Errorf("second instance did not see the volume data:\n%s", logs)
	}
	if !strings.Contains(tailLogs(env.dir, first), "check bye=1") {
		t.Error("first instance was not stopped gracefully")
	}
	// Removing the manifest stops the workload and releases everything.
	os.Remove(filepath.Join(boxes, "smoke.yaml"))
	deadline := time.Now().Add(30 * time.Second)
	for len(env.e.Instances()) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if left := env.e.Instances(); len(left) != 0 {
		t.Errorf("instances left after removal: %+v", left)
	}
	if ids, _ := env.rc.List(context.Background()); len(ids) != 0 {
		t.Errorf("containers left: %v", ids)
	}
	if w, _ := env.vols.Writer("smoke-data"); w != "" {
		t.Errorf("volume still reserved by %s", w)
	}
	cancel()
	<-done
}

// smokeBox is the standalone smoke manifest; memory is the request.
func smokeBox(host, memory string) string {
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: smoke}
spec: {members: [{kind: Workload, name: app}, {kind: Volume, name: smoke-data}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: app}
spec:
  image: ` + host + `/smoke/app:1
  replicas: 1
  resources: {requests: {cpu: 100m, memory: ` + memory + `}}
  volumes: [{name: smoke-data, mountPath: /data}]
  readiness: {path: /healthz, port: 8080}
`
}

// The smoke manifests are valid, so a root-only run does not fail on them.
func TestSmokeBoxParses(t *testing.T) {
	for _, m := range []string{"64Mi", "96Mi"} {
		if _, err := manifest.Parse(strings.NewReader(smokeBox("127.0.0.1:5000", m))); err != nil {
			t.Errorf("%s: %v", m, err)
		}
	}
}
