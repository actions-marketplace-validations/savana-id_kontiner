// Package scenario holds cross-package tests for the KON-4.9 failure scenarios
// in DESIGN.md ("Kegagalan, observabilitas, dan upgrade"): load balancing,
// worker loss and recovery, disk pressure, and control-plane loss. Each test
// drives the real packages together without a host; the same scenarios are
// repeated on a lab cluster using docs/testing.md before KON-4.9 is DONE.
package scenario

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/ingress"
	"github.com/savana-id/kontiner/internal/logbuf"
	"github.com/savana-id/kontiner/internal/scheduler"
	"github.com/savana-id/kontiner/internal/service"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/vertical"
	"github.com/savana-id/kontiner/internal/worker"
)

const gib = 1 << 30

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func newCluster(t *testing.T, names ...string) (*store.MemKV, *cluster.NodeRegistry) {
	t.Helper()
	kv := store.NewMemKV()
	reg := cluster.NewNodeRegistry(kv)
	for _, n := range names {
		err := reg.Register(cluster.Node{Name: n, Arch: "amd64",
			Allocatable: cluster.Resources{CPUMillis: 4000, MemBytes: 8 * gib}, FreeDiskBytes: 100 * gib})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reg.Heartbeat(n, t0); err != nil {
			t.Fatal(err)
		}
	}
	return kv, reg
}

func nodes(t *testing.T, reg *cluster.NodeRegistry) []cluster.Node {
	t.Helper()
	ns, err := reg.List()
	if err != nil {
		t.Fatal(err)
	}
	return ns
}

var web = scheduler.Request{Resources: cluster.Resources{CPUMillis: 500, MemBytes: gib}}

func count(placements []string) map[string]int {
	c := map[string]int{}
	for _, p := range placements {
		c[p]++
	}
	return c
}

// --- Load balancing ---------------------------------------------------------

// Replicas spread across workers, and ingress balances over exactly the ready
// endpoints of the current generation; with none ready, it answers 503.
func TestLoadBalancing(t *testing.T) {
	_, reg := newCluster(t, "w1", "w2", "w3")
	res := scheduler.Schedule(web, 4, nodes(t, reg))
	if len(res.Unschedulable) != 0 {
		t.Fatalf("unschedulable: %+v", res.Unschedulable)
	}
	c := count(res.Placements)
	if len(c) != 3 || c["w1"]+c["w2"]+c["w3"] != 4 {
		t.Fatalf("replicas not spread over all workers: %v", c)
	}
	for n, k := range c {
		if k > 2 {
			t.Errorf("%s holds %d of 4 replicas", n, k)
		}
	}

	const gen = 7
	eps := []service.Endpoint{
		{Instance: "i1", WorkerIP: "10.0.0.1", Port: 8080, Generation: gen, Ready: true},
		{Instance: "i2", WorkerIP: "10.0.0.2", Port: 8080, Generation: gen, Ready: true},
		{Instance: "i3", WorkerIP: "10.0.0.3", Port: 8080, Generation: gen, Ready: true},
		{Instance: "old", WorkerIP: "10.0.0.9", Port: 8080, Generation: gen - 1, Ready: true}, // previous assignment
		{Instance: "warming", WorkerIP: "10.0.0.4", Port: 8080, Generation: gen, Ready: false},
	}
	rules := []ingress.Rule{{Host: "notes.lab.example", Path: "/", Service: "notes", TLSRef: "kv/ingress/notes"}}
	render := func(eps []service.Endpoint) string {
		cfg, err := ingress.RenderConfig(rules, map[string][]string{"notes": service.Backends(eps, gen)})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := render(eps)
	if got := strings.Count(cfg, "    server "); got != 3 {
		t.Errorf("upstream has %d servers, want 3 ready current-generation endpoints:\n%s", got, cfg)
	}
	for _, bad := range []string{"10.0.0.9", "10.0.0.4"} {
		if strings.Contains(cfg, bad) {
			t.Errorf("stale or unready backend %s in upstream", bad)
		}
	}

	// One replica fails readiness: it leaves the upstream.
	eps[1].Ready = false
	if cfg := render(eps); strings.Count(cfg, "    server ") != 2 || strings.Contains(cfg, "10.0.0.2") {
		t.Errorf("failed replica still balanced:\n%s", cfg)
	}
	// Nothing ready: the location returns 503 instead of proxying.
	for i := range eps {
		eps[i].Ready = false
	}
	if cfg := render(eps); !strings.Contains(cfg, "return 503;") || strings.Contains(cfg, "upstream ") {
		t.Errorf("no backends must answer 503:\n%s", cfg)
	}
}

// --- Worker loss and recovery -----------------------------------------------

// A worker that stops heartbeating is fenced: its token stops working, no
// replacement lands on it, stateless replicas reschedule elsewhere, and it
// only returns after proof its instances and volumes stopped — still cordoned.
func TestWorkerLossAndRecovery(t *testing.T) {
	_, reg := newCluster(t, "w1", "w2", "w3")
	const grace = 30 * time.Second
	now := t0.Add(2 * time.Minute)
	for _, n := range []string{"w1", "w3"} {
		if _, err := reg.Heartbeat(n, now); err != nil {
			t.Fatal(err)
		}
	}
	var lost []string
	for _, n := range nodes(t, reg) {
		if n.Unhealthy(now, grace) {
			lost = append(lost, n.Name)
		}
	}
	if len(lost) != 1 || lost[0] != "w2" {
		t.Fatalf("unhealthy = %v, want [w2]", lost)
	}

	before, _ := reg.Get("w2")
	fenced, err := reg.Fence("w2", []string{"i-web-2"}, []string{"notes-data"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if fenced.ValidToken(before.FenceEpoch) {
		t.Error("partitioned worker's old token still valid after fencing")
	}

	res := scheduler.Schedule(web, 3, nodes(t, reg))
	if c := count(res.Placements); c["w2"] != 0 || len(res.Placements) != 3 {
		t.Errorf("replacements placed on fenced worker or not all placed: %v", c)
	}

	// Partial evidence (volume still mounted) must not unfence.
	_, err = reg.Unfence("w2", cluster.StopEvidence{Method: "stop", StoppedInstances: []string{"i-web-2"}})
	if !errors.Is(err, cluster.ErrInsufficientEvidence) {
		t.Fatalf("unfence with partial evidence: err = %v", err)
	}
	// Complete coverage but an unknown proof method must not unfence either.
	_, err = reg.Unfence("w2", cluster.StopEvidence{Method: "agent-report",
		StoppedInstances: []string{"i-web-2"}, UnmountedVolumes: []string{"notes-data"}})
	if !errors.Is(err, cluster.ErrInsufficientEvidence) {
		t.Fatalf("unfence with unknown method: err = %v", err)
	}
	back, err := reg.Unfence("w2", cluster.StopEvidence{Method: "stop",
		StoppedInstances: []string{"i-web-2"}, UnmountedVolumes: []string{"notes-data"}})
	if err != nil {
		t.Fatal(err)
	}
	if back.Fenced || !back.Cordoned {
		t.Errorf("after unfence: fenced=%v cordoned=%v, want unfenced but cordoned", back.Fenced, back.Cordoned)
	}
	if ok, _ := scheduler.Fit(back, web); ok {
		t.Error("recovered worker takes placements before an operator uncordons it")
	}
}

// --- Disk pressure ----------------------------------------------------------

// A worker low on disk reports pressure: no placement or move staging lands
// there, unreferenced image cache and logs of removed instances are cleaned,
// active data is kept, and the node returns once space is back.
func TestDiskPressure(t *testing.T) {
	_, reg := newCluster(t, "w1", "w2")
	dp := &worker.DiskPressure{MinFreeBytes: 5 * gib, MinFreeRatio: 0.05}
	const total = 200 * gib

	if p := dp.Observe(8*gib, total); !p {
		t.Fatal("8 GiB free of 200 GiB should be pressure (threshold 10 GiB)")
	}
	if _, err := reg.ReportDisk("w1", 8*gib, true); err != nil {
		t.Fatal(err)
	}

	// No new placement, even for a request that asks for no disk.
	res := scheduler.Schedule(web, 2, nodes(t, reg))
	if c := count(res.Placements); c["w1"] != 0 {
		t.Errorf("placed on pressured worker: %v", c)
	}
	// No move staging: a stateful resize that must move avoids w1.
	ns := nodes(t, reg)
	for i := range ns {
		if ns[i].Name == "w2" {
			ns[i].Volumes = []string{"db-data"}
			ns[i].Allocated = cluster.Resources{CPUMillis: 3500, MemBytes: gib}
		}
	}
	_, err := vertical.PlanResize(vertical.Workload{Name: "db", Stateful: true, Volumes: []string{"db-data"},
		VolumeBytes: gib, Old: cluster.Resources{CPUMillis: 500, MemBytes: gib},
		Instances: []vertical.Instance{{ID: "d1", Node: "w2"}}},
		cluster.Resources{CPUMillis: 2000, MemBytes: gib}, ns)
	if !errors.Is(err, vertical.ErrNoCapacity) || !strings.Contains(err.Error(), "disk pressure") {
		t.Errorf("move staged onto pressured worker: %v", err)
	}

	// Cleanup: unreferenced cache goes, the running image stays.
	cache := image.NewCache(t.TempDir())
	mk := func(hex string) image.Digest {
		d := image.Digest{Algorithm: "sha256", Hex: strings.Repeat(hex, 64)}
		st, _ := cache.Stage()
		os.WriteFile(filepath.Join(st.RootfsDir(), "layer"), make([]byte, 4096), 0o600)
		st.Commit(d)
		return d
	}
	running, unused := mk("a"), mk("b")
	pr, err := cache.Prune(map[image.Digest]bool{running: true}, time.Hour, time.Now())
	if err != nil || !cache.Has(running) || cache.Has(unused) || pr.FreedBytes == 0 {
		t.Errorf("prune: %+v err=%v", pr, err)
	}
	// Logs of a removed instance go before an active one's.
	logs := t.TempDir()
	for _, id := range []string{"active", "removed"} {
		os.MkdirAll(filepath.Join(logs, id), 0o700)
		os.WriteFile(filepath.Join(logs, id, "console.log"), make([]byte, 1000), 0o600)
	}
	if err := logbuf.EnforceQuota(logs, map[string]bool{"active": true}, 1500); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(logs, "active", "console.log")); err != nil {
		t.Error("active instance log removed under pressure")
	}
	if _, err := os.Stat(filepath.Join(logs, "removed")); !os.IsNotExist(err) {
		t.Error("removed instance log kept under pressure")
	}

	// Space recovers past the release margin: pressure clears, placement resumes.
	if dp.Observe(10*gib+gib/2, total) {
		// still inside the hysteresis band: expected
	} else {
		t.Error("pressure cleared inside the release margin")
	}
	if dp.Observe(20*gib, total) {
		t.Fatal("pressure did not clear with 20 GiB free")
	}
	n, err := reg.ReportDisk("w1", 20*gib, false)
	if err != nil {
		t.Fatal(err)
	}
	if ok, why := scheduler.Fit(n, web); !ok {
		t.Errorf("worker still rejected after recovery: %s", why)
	}
}

// --- Control-plane loss -----------------------------------------------------

type failingValidator struct{ fail bool }

func (v *failingValidator) Check(context.Context, string) error {
	if v.fail {
		return errors.New("nginx -t failed")
	}
	return nil
}

// When the master/etcd is lost, ingress keeps serving its last route config;
// after etcd is restored from a snapshot the cluster state is intact, the
// epoch moves forward, and a worker status from before the loss cannot
// overwrite the newer assignment.
func TestControlPlaneLoss(t *testing.T) {
	kv, reg := newCluster(t, "w1", "w2")
	if _, err := reg.Cordon("w2"); err != nil {
		t.Fatal(err)
	}

	// Ingress holds the last good config through the outage; a broken
	// candidate pushed during recovery does not replace it.
	v := &failingValidator{}
	m := ingress.NewManager(v)
	good := "upstream svc_notes { server 10.0.0.1:8080; }"
	gen, err := m.Apply(context.Background(), good)
	if err != nil {
		t.Fatal(err)
	}
	v.fail = true
	if _, err := m.Apply(context.Background(), "garbage"); err == nil {
		t.Fatal("invalid candidate accepted")
	}
	if active, g := m.Active(); active != good || g != gen {
		t.Errorf("ingress lost its last good routes: gen %d→%d", gen, g)
	}

	// etcd backup, total loss, restore.
	var snap bytes.Buffer
	if err := kv.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	epochBefore := kv.Epoch()
	restored := store.NewMemKV()
	if err := restored.Restore(bytes.NewReader(snap.Bytes())); err != nil {
		t.Fatal(err)
	}
	if restored.Epoch() <= epochBefore {
		t.Errorf("epoch %d → %d: restore must move the control-plane epoch forward", epochBefore, restored.Epoch())
	}
	reg2 := cluster.NewNodeRegistry(restored)
	ns := nodes(t, reg2)
	if len(ns) != 2 {
		t.Fatalf("restored nodes = %d, want 2", len(ns))
	}
	w2, _ := reg2.Get("w2")
	if !w2.Cordoned {
		t.Error("cordon lost across restore")
	}
	// Mutations continue on the restored store with CAS intact.
	if _, err := reg2.Heartbeat("w1", t0.Add(time.Hour)); err != nil {
		t.Errorf("mutation after restore: %v", err)
	}

	// A worker report for the assignment generation from before the outage
	// is rejected once the restored controller has moved to a newer one.
	const reportedGen, currentGen = 4, 5
	if cluster.AcceptStatus(currentGen, reportedGen) {
		t.Error("stale status accepted after control-plane recovery")
	}
	if !cluster.AcceptStatus(currentGen, currentGen) {
		t.Error("current status rejected")
	}
}
