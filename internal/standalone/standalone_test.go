package standalone

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
)

// fakeExec: instances become Ready at once; a Stop completes (Stopped,
// volumes unmounted) at once unless holdStops is set.
type fakeExec struct {
	mu        sync.Mutex
	inst      map[string]*agent.ExecStatus
	assigned  map[string]master.Assignment
	holdStops bool
	stopping  map[string]bool
}

func newFakeExec() *fakeExec {
	return &fakeExec{inst: map[string]*agent.ExecStatus{}, assigned: map[string]master.Assignment{}, stopping: map[string]bool{}}
}

func (f *fakeExec) Start(_ context.Context, a master.Assignment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.inst[a.InstanceID]; !ok {
		f.inst[a.InstanceID] = &agent.ExecStatus{InstanceID: a.InstanceID, Phase: instance.PhaseReady, Ready: true}
		f.assigned[a.InstanceID] = a
	}
	return nil
}

func (f *fakeExec) Stop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.inst[id]
	if !ok || st.Phase.Terminal() {
		return nil
	}
	if f.holdStops {
		f.stopping[id] = true
		st.Ready = false
		return nil
	}
	st.Phase, st.Ready, st.VolumesUnmounted = instance.PhaseStopped, false, true
	return nil
}

// release completes held stops.
func (f *fakeExec) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdStops = false
	for id := range f.stopping {
		st := f.inst[id]
		st.Phase, st.Ready, st.VolumesUnmounted = instance.PhaseStopped, false, true
	}
	f.stopping = map[string]bool{}
}

func (f *fakeExec) fail(id, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.inst[id]
	st.Phase, st.Ready, st.Reason, st.VolumesUnmounted = instance.PhaseFailed, false, reason, true
}

func (f *fakeExec) Forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.inst[id]; ok && st.Phase.Terminal() {
		delete(f.inst, id)
	}
}

func (f *fakeExec) Instances() []agent.ExecStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []agent.ExecStatus
	for _, st := range f.inst {
		out = append(out, *st)
	}
	return out
}

// running returns non-terminal instance IDs, sorted.
func (f *fakeExec) running() []string {
	var ids []string
	for _, st := range f.Instances() {
		if !st.Phase.Terminal() {
			ids = append(ids, st.InstanceID)
		}
	}
	sort.Strings(ids)
	return ids
}

func (f *fakeExec) image(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.assigned[id].Image
}

type rig struct {
	t   *testing.T
	c   *Controller
	ex  *fakeExec
	now time.Time
	log *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	r := &rig{t: t, ex: newFakeExec(), now: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), log: &bytes.Buffer{}}
	r.c = &Controller{Dir: t.TempDir(), Exec: r.ex, Node: "w1", Log: r.log, Now: func() time.Time { return r.now }}
	return r
}

const boxYAML = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec: {members: [{kind: Workload, name: web}MEMBERS]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:TAG
  replicas: REPLICAS
  resources: {requests: {cpu: 250m, memory: 64Mi}}
VOLUMES`

func (r *rig) write(name, tag string, replicas int, volume bool) {
	r.t.Helper()
	vols, members := "", ""
	if volume {
		vols = "  volumes: [{name: data, mountPath: /data}]\n"
		members = ", {kind: Volume, name: data}"
	}
	doc := strings.NewReplacer("TAG", tag, "REPLICAS", string(rune('0'+replicas)), "VOLUMES", vols, "MEMBERS", members).Replace(boxYAML)
	p := filepath.Join(r.c.Dir, name)
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		r.t.Fatal(err)
	}
	// A distinct mtime so the controller notices every write.
	r.now = r.now.Add(time.Second)
	os.Chtimes(p, r.now, r.now)
}

func (r *rig) pass(n int) {
	for i := 0; i < n; i++ {
		r.c.Reconcile(context.Background())
	}
}

func TestStartsReplicas(t *testing.T) {
	r := newRig(t)
	r.write("shop.yaml", "1.0", 2, false)
	r.pass(1)
	ids := r.ex.running()
	if len(ids) != 2 {
		t.Fatalf("running = %v", ids)
	}
	a := r.ex.assigned[ids[0]]
	if !strings.HasPrefix(ids[0], "shop-web-") || a.Image != "registry.lab.example/web:1.0" || a.WorkloadID != "shop/web" ||
		a.Resources.CPUMillis != 250 || a.Resources.MemBytes != 64<<20 || a.Node != "w1" || a.ImageDigest != "" {
		t.Errorf("assignment = %+v", a.Assignment)
	}
	r.pass(3)
	if got := r.ex.running(); len(got) != 2 || got[0] != ids[0] {
		t.Errorf("instances churned: %v -> %v", ids, got)
	}
}

func TestFailedInstanceReplacedWithBackoff(t *testing.T) {
	r := newRig(t)
	r.write("shop.yaml", "1.0", 1, false)
	r.pass(1)
	first := r.ex.running()[0]
	r.ex.fail(first, "exited with code 1")
	r.pass(1)
	if len(r.ex.running()) != 0 {
		t.Fatal("replaced without backoff")
	}
	if len(r.ex.Instances()) != 0 {
		t.Error("failed instance not forgotten")
	}
	r.now = r.now.Add(MinBackoff)
	r.pass(1)
	second := r.ex.running()
	if len(second) != 1 || second[0] == first {
		t.Fatalf("replacement = %v", second)
	}
	// The second failure in a row waits twice as long.
	r.ex.fail(second[0], "exited with code 1")
	r.pass(1)
	r.now = r.now.Add(MinBackoff)
	r.pass(1)
	if len(r.ex.running()) != 0 {
		t.Error("backoff did not grow")
	}
	r.now = r.now.Add(MinBackoff)
	r.pass(1)
	if len(r.ex.running()) != 1 {
		t.Error("not replaced after the longer backoff")
	}
	if !strings.Contains(r.log.String(), "exited with code 1") {
		t.Errorf("failure not logged:\n%s", r.log)
	}
}

// A changed spec with a volume starts the new instance only after the old
// one stopped and released its volumes: never two writers.
func TestSpecChangeWithVolumeIsSingleWriter(t *testing.T) {
	r := newRig(t)
	r.write("shop.yaml", "1.0", 1, true)
	r.pass(1)
	if len(r.ex.running()) == 0 {
		t.Fatalf("nothing started:\n%s", r.log)
	}
	old := r.ex.running()[0]
	r.ex.holdStops = true
	r.write("shop.yaml", "2.0", 1, true)
	for i := 0; i < 5; i++ {
		r.pass(1)
		if n := len(r.ex.running()); n > 1 {
			t.Fatalf("pass %d: %d instances run at once: %v", i, n, r.ex.running())
		}
	}
	if got := r.ex.running(); len(got) != 1 || got[0] != old {
		t.Fatalf("while the old instance stops: %v", got)
	}
	r.ex.release()
	r.pass(2)
	got := r.ex.running()
	if len(got) != 1 || got[0] == old || r.ex.image(got[0]) != "registry.lab.example/web:2.0" {
		t.Errorf("after the old one stopped: %v", got)
	}
	if len(r.ex.Instances()) != 1 {
		t.Errorf("old instance not forgotten: %v", r.ex.Instances())
	}
}

// Changing only the replica count scales without replacing instances.
func TestScaleKeepsInstances(t *testing.T) {
	r := newRig(t)
	r.write("shop.yaml", "1.0", 3, false)
	r.pass(1)
	before := r.ex.running()
	r.write("shop.yaml", "1.0", 1, false)
	r.pass(2)
	after := r.ex.running()
	if len(after) != 1 || after[0] != before[0] {
		t.Errorf("scale down: %v -> %v", before, after)
	}
	r.write("shop.yaml", "1.0", 2, false)
	r.pass(1)
	if got := r.ex.running(); len(got) != 2 || !contains(got, before[0]) {
		t.Errorf("scale up: %v", got)
	}
}

func TestInvalidEditKeepsRunningAndRemovalStops(t *testing.T) {
	r := newRig(t)
	r.write("shop.yaml", "1.0", 2, false)
	r.pass(1)
	ids := r.ex.running()
	p := filepath.Join(r.c.Dir, "shop.yaml")
	os.WriteFile(p, []byte("kind: Box\nmetadata: {name: shop}\nspec: [broken"), 0o600)
	r.now = r.now.Add(time.Second)
	os.Chtimes(p, r.now, r.now)
	r.pass(2)
	if got := r.ex.running(); strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Errorf("invalid edit changed instances: %v -> %v", ids, got)
	}
	if !strings.Contains(r.log.String(), "keeping the previous version") {
		t.Errorf("log:\n%s", r.log)
	}
	os.Remove(p)
	r.pass(2)
	if len(r.ex.Instances()) != 0 {
		t.Errorf("instances left after removal: %v", r.ex.Instances())
	}
}

// Instances the controller did not start (recovered after an agent
// restart) are stopped and forgotten.
func TestForeignInstancesRetired(t *testing.T) {
	r := newRig(t)
	r.ex.inst["shop-web-deadbeef"] = &agent.ExecStatus{InstanceID: "shop-web-deadbeef", Phase: instance.PhaseFailed, Reason: "agent restarted", VolumesUnmounted: true}
	r.ex.inst["shop-web-cafecafe"] = &agent.ExecStatus{InstanceID: "shop-web-cafecafe", Phase: instance.PhaseReady, Ready: true}
	r.pass(2)
	if len(r.ex.Instances()) != 0 {
		t.Errorf("foreign instances left: %v", r.ex.Instances())
	}
}

func TestDuplicateBoxIgnored(t *testing.T) {
	r := newRig(t)
	r.write("a.yaml", "1.0", 1, false)
	r.write("b.yaml", "2.0", 1, false)
	r.pass(1)
	got := r.ex.running()
	if len(got) != 1 || r.ex.image(got[0]) != "registry.lab.example/web:1.0" {
		t.Errorf("running = %v", got)
	}
	if !strings.Contains(r.log.String(), "already defined in a.yaml") {
		t.Errorf("log:\n%s", r.log)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// A changed spec stops the old instances before starting new ones, also
// without volumes (standalone mode has no surge).
func TestSpecChangeStopsOldFirst(t *testing.T) {
	r := newRig(t)
	r.write("shop.yaml", "1.0", 2, false)
	r.pass(1)
	r.ex.holdStops = true
	r.write("shop.yaml", "2.0", 2, false)
	r.pass(3)
	for _, id := range r.ex.running() {
		if r.ex.image(id) != "registry.lab.example/web:1.0" {
			t.Fatalf("new instance %s started while old ones still stop", id)
		}
	}
	r.ex.release()
	r.pass(2)
	got := r.ex.running()
	if len(got) != 2 || r.ex.image(got[0]) != "registry.lab.example/web:2.0" || r.ex.image(got[1]) != "registry.lab.example/web:2.0" {
		t.Errorf("after rollout: %v", got)
	}
}

// A failed instance whose teardown has not released its volume yet blocks
// its replacement, even after the backoff.
func TestFailedStatefulWaitsForVolume(t *testing.T) {
	r := newRig(t)
	r.write("shop.yaml", "1.0", 1, true)
	r.pass(1)
	first := r.ex.running()[0]
	r.ex.mu.Lock()
	st := r.ex.inst[first]
	st.Phase, st.Ready, st.VolumesUnmounted = instance.PhaseFailed, false, false // teardown in progress
	r.ex.mu.Unlock()
	r.pass(1)
	r.now = r.now.Add(time.Hour)
	r.pass(3)
	if got := r.ex.running(); len(got) != 0 {
		t.Fatalf("replacement started while the volume is attached: %v", got)
	}
	r.ex.mu.Lock()
	st.VolumesUnmounted = true
	r.ex.mu.Unlock()
	r.pass(2)
	if got := r.ex.running(); len(got) != 1 || got[0] == first {
		t.Errorf("after release: %v", got)
	}
}
