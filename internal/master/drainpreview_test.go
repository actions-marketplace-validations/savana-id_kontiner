package master

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// app is a Box with one stateless workload "web".
func app(box string, replicas, cpu int, extra string) string {
	return fmt.Sprintf(`apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: %s}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: %d
  resources: {requests: {cpu: %dm, memory: 64Mi}}
%s`, box, replicas, cpu, extra)
}

func (l *lab) run(docs ...string) {
	l.t.Helper()
	for _, d := range docs {
		if op := l.until(l.applyDoc(d).ID, nil); op.Phase != operation.Succeeded {
			l.t.Fatalf("apply: %s %s", op.Phase, op.Reason)
		}
	}
}

func (l *lab) preview(node string) sdk.DrainPreview {
	l.t.Helper()
	before, _ := l.m.KV.List("")
	p, err := l.m.PreviewDrain(node, l.now)
	if err != nil {
		l.t.Fatal(err)
	}
	if after, _ := l.m.KV.List(""); !reflect.DeepEqual(before, after) {
		l.t.Fatal("the preview changed the state")
	}
	return p
}

func workloadOf(t *testing.T, p sdk.DrainPreview, box string) sdk.DrainWorkload {
	t.Helper()
	for _, w := range p.Workloads {
		if w.Box == box {
			return w
		}
	}
	t.Fatalf("no workload of %s in %+v", box, p.Workloads)
	return sdk.DrainWorkload{}
}

// drainAndCompare drains as previewed and checks that it does what p says.
func (l *lab) drainAndCompare(node string, p sdk.DrainPreview) {
	l.t.Helper()
	before, _, _ := l.m.assignments()
	if _, err := l.m.DrainNodeAt(node, p.Version, "ops/alice", l.now); err != nil {
		l.t.Fatal(err)
	}
	low := map[string]int{}
	observe := func() {
		all, _, _ := l.m.assignments()
		nodes, _, _ := l.m.nodeMap()
		n := readyNow(all, nodes)
		for _, w := range p.Workloads {
			key := w.Box + "/" + w.Workload
			if old, ok := low[key]; !ok || n[key] < old {
				low[key] = n[key]
			}
		}
	}
	observe()
	for range 60 {
		l.now = l.now.Add(2 * time.Second)
		if err := l.m.Reconcile(l.now); err != nil {
			l.t.Fatal(err)
		}
		observe()
		l.workers()
	}
	after, _, _ := l.m.assignments()
	nodes, _, _ := l.m.nodeMap()
	end := readyNow(after, nodes)
	placed := map[string]int{}
	for id, a := range after {
		if _, old := before[id]; !old && !a.Stop && a.Job == "" {
			placed[a.Box+"/"+a.Workload]++
		}
	}
	said := map[string]string{}
	for _, w := range p.Workloads {
		key, moves := w.Box+"/"+w.Workload, 0
		for _, i := range w.Instances {
			said[i.ID] = i.Outcome
			a, left := after[i.ID]
			if stays := i.Outcome == sdk.DrainStays || i.Outcome == sdk.DrainFinishes; stays != (left && !a.Stop) {
				l.t.Errorf("%s: preview says %s, left %v", i.ID, i.Outcome, left)
			}
			if i.Outcome == sdk.DrainMoves {
				moves++
			}
		}
		if w.CronJob {
			continue
		}
		if low[key] != w.MinReady || end[key] != w.ReadyAfter || placed[key] != len(w.Targets) || moves > placed[key] {
			l.t.Errorf("%s: preview %+v; the drain had at least %d ready, %d at the end, %d placed", key, w, low[key], end[key], placed[key])
		}
	}
	for id, a := range before {
		if x, left := after[id]; !a.Stop && (!left || x.Stop) && said[id] == "" {
			l.t.Errorf("%s was replaced, but the preview does not have it", id)
		}
	}
}

func TestDrainDoesWhatItsPreviewShows(t *testing.T) {
	one := func(p sdk.DrainPreview, t *testing.T) sdk.DrainWorkload { return workloadOf(t, p, "shop") }
	for name, tc := range map[string]struct {
		nodes []cluster.Node // "a" is drained
		docs  []string
		prep  func(*lab)
		check func(*testing.T, sdk.DrainPreview)
	}{
		"room elsewhere": {nodes: []cluster.Node{node("a", 4000), node("b", 4000), node("c", 4000)}, docs: []string{app("shop", 4, 500, "")},
			check: func(t *testing.T, p sdk.DrainPreview) {
				if w := one(p, t); w.Downtime || w.MinReady != 4 || w.ReadyAfter != 4 || w.Reason != "" || w.Instances[0].Outcome != sdk.DrainMoves {
					t.Errorf("%+v", w)
				}
			}},
		"no room at all": {nodes: []cluster.Node{node("a", 1000), node("b", 400)}, docs: []string{app("shop", 2, 500, "")},
			check: func(t *testing.T, p sdk.DrainPreview) {
				w := one(p, t)
				if w.Downtime || w.MinReady != 2 || len(w.Instances) != 2 || w.Instances[0].Outcome != sdk.DrainStays || !strings.Contains(w.Instances[0].Reason, "insufficient cpu") {
					t.Errorf("%+v", w)
				}
			}},
		"room for one": {nodes: []cluster.Node{node("a", 2000), node("b", 0)}, docs: []string{app("shop", 2, 500, "")},
			prep: func(l *lab) { l.setCPU("b", 500) },
			check: func(t *testing.T, p sdk.DrainPreview) {
				w := one(p, t)
				if got := w.Instances[0].Outcome + " " + w.Instances[1].Outcome; got != "moves stays" && got != "stays moves" {
					t.Errorf("%+v", w)
				}
				if w.Reason == "" || len(p.Nodes) != 1 || p.Nodes[0].Allocated.CPUMillis != 0 || p.Nodes[0].AllocatedAfter.CPUMillis != 500 {
					t.Errorf("%+v %+v", w, p.Nodes)
				}
			}},
		"one replica that may be unavailable": {nodes: []cluster.Node{node("a", 1000), node("b", 0)}, docs: []string{app("shop", 1, 500, "  rollout: {maxUnavailable: 1}\n")},
			prep: func(l *lab) { l.setCPU("b", 1000) },
			check: func(t *testing.T, p sdk.DrainPreview) {
				if w := one(p, t); !w.Downtime || w.MinReady != 0 || w.ReadyAfter != 1 {
					t.Errorf("%+v", w)
				}
			}},
		"it stops and has no room": {nodes: []cluster.Node{node("a", 1000), node("b", 100)}, docs: []string{app("shop", 1, 500, "  rollout: {maxUnavailable: 1}\n")},
			check: func(t *testing.T, p sdk.DrainPreview) {
				if w := one(p, t); !w.Downtime || w.ReadyAfter != 0 || w.Instances[0].Outcome != sdk.DrainStops || w.Reason == "" {
					t.Errorf("%+v", w)
				}
			}},
		"volumes stay": {nodes: []cluster.Node{node("a", 4000, "data"), node("b", 4000)}, docs: []string{statefulDoc("1"), app("shop", 2, 500, "")},
			check: func(t *testing.T, p sdk.DrainPreview) {
				if w := workloadOf(t, p, "db"); w.Downtime || w.Instances[0].Outcome != sdk.DrainStays || w.Instances[0].Reason != BlockedByVolumes || w.MinReady != 1 {
					t.Errorf("%+v", w)
				}
			}},
		"a cordoned target": {nodes: []cluster.Node{node("a", 4000), node("b", 4000)}, docs: []string{app("shop", 2, 500, "")},
			prep: func(l *lab) { l.m.Nodes.Cordon("b") },
			check: func(t *testing.T, p sdk.DrainPreview) {
				if w := one(p, t); w.Instances[0].Outcome != sdk.DrainStays || p.Nodes[0].Unavailable != "node is cordoned" {
					t.Errorf("%+v %+v", w, p.Nodes)
				}
			}},
		"a Box elsewhere takes room": {nodes: []cluster.Node{node("a", 2000), node("b", 1000)}, docs: []string{app("other", 1, 800, ""), app("shop", 1, 500, "")},
			prep: func(l *lab) {
				for _, a := range l.live()["a"] { // needs both on known nodes
					if a.Box == "other" {
						l.move(a.InstanceID, "b")
					}
				}
				for _, a := range l.live()["b"] {
					if a.Box == "shop" {
						l.move(a.InstanceID, "a")
					}
				}
			},
			check: func(t *testing.T, p sdk.DrainPreview) {
				if len(p.Workloads) != 1 || one(p, t).Instances[0].Outcome != sdk.DrainStays {
					t.Errorf("%+v", p.Workloads)
				}
			}},
		"an empty node": {nodes: []cluster.Node{node("a", 100), node("b", 4000)}, docs: []string{app("shop", 1, 500, "")},
			check: func(t *testing.T, p sdk.DrainPreview) {
				if len(p.Workloads) != 0 {
					t.Errorf("%+v", p.Workloads)
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, tc.nodes...)
			for _, d := range tc.docs {
				l.run(d)
			}
			if tc.prep != nil {
				tc.prep(l)
			}
			p := l.preview("a")
			tc.check(t, p)
			l.drainAndCompare("a", p)
		})
	}
}

func (l *lab) setCPU(node string, cpu int64) {
	l.t.Helper()
	it, err := l.m.KV.Get("nodes/" + node)
	if err != nil {
		l.t.Fatal(err)
	}
	raw := strings.Replace(string(it.Value), `"cpuMillis":0`, fmt.Sprintf(`"cpuMillis":%d`, cpu), 1)
	if _, err := l.m.KV.Put("nodes/"+node, []byte(raw), it.Revision); err != nil {
		l.t.Fatal(err)
	}
}

// move rewrites where an instance runs, to set up a test.
func (l *lab) move(id, node string) {
	l.t.Helper()
	all, revs, _ := l.m.assignments()
	a := all[id]
	a.Node = node
	if err := l.m.putAssignment(a, revs[id]); err != nil {
		l.t.Fatal(err)
	}
}

func TestPreviewDrainListsCronJobRuns(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	l.run(app("shop", 2, 500, ""))
	for i, a := range []Assignment{{Stop: true, Keep: true}, {}} { // ended, running
		a.InstanceID, a.Box, a.Workload, a.Job, a.Node = fmt.Sprint("shop-backup-", i), "shop", "backup", "backup", "a"
		if err := l.m.putAssignment(a, 0); err != nil {
			t.Fatal(err)
		}
	}
	p := l.preview("a")
	w := p.Workloads[len(p.Workloads)-1]
	if !w.CronJob || w.Workload != "backup" || len(w.Instances) != 1 || w.Instances[0].ID != "shop-backup-1" || w.Instances[0].Outcome != sdk.DrainFinishes {
		t.Errorf("%+v", p.Workloads)
	}
}

func TestPreviewDrainWarnsOfAnotherRollout(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	l.run(app("shop", 2, 500, ""))
	l.behave["bad"] = "fail"
	bad := strings.Replace(app("shop", 2, 500, ""), "web:1", "web:bad", 1)
	if op := l.until(l.applyDoc(bad).ID, nil); op.Phase != operation.Failed {
		t.Fatalf("%s", op.Phase)
	}
	p := l.preview("a")
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "revision 2 was never rolled out successfully") {
		t.Errorf("warnings: %q", p.Warnings)
	}
	// It replaces the instance on b too.
	if w := workloadOf(t, p, "shop"); len(w.Instances) != 2 || w.Revision != 2 {
		t.Errorf("%+v", w)
	}
}

func TestPreviewDrainOfASilentNode(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	l.run(app("shop", 2, 500, ""))
	p := l.preview("a")
	l.silent["a"] = true
	l.now = l.now.Add(time.Minute)
	l.workers()
	q := l.preview("a")
	if len(q.Warnings) != 1 || !strings.Contains(q.Warnings[0], "does not answer") || q.Version == p.Version {
		t.Errorf("%+v", q)
	}
	if _, err := l.m.DrainNodeAt("a", p.Version, "ops/alice", l.now); !errors.Is(err, ErrStaleDrain) {
		t.Errorf("drain: %v", err)
	}
}

// A silent node never confirms that an instance stopped, so the drain gets no
// further than the room to surge.
func TestDrainOfASilentNodeDoesWhatItsPreviewShows(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 0))
	l.run(app("shop", 3, 500, ""))
	l.setCPU("b", 4000)
	l.silent["a"] = true
	l.now = l.now.Add(time.Minute)
	l.workers()
	p := l.preview("a")
	n := map[string]int{}
	for _, i := range workloadOf(t, p, "shop").Instances {
		n[i.Outcome]++
	}
	if n[sdk.DrainMoves] != 1 || n[sdk.DrainStays] != 2 {
		t.Errorf("%+v", p.Workloads)
	}
	l.drainAndCompare("a", p)
}

func TestDrainNodeAtRefusesWhatHasChanged(t *testing.T) {
	setup := func(t *testing.T) *lab {
		l := newLab(t, node("a", 2000), node("b", 2000), node("c", 2000))
		l.run(app("shop", 3, 500, ""))
		return l
	}
	refused := func(t *testing.T, l *lab, version string, want error) {
		t.Helper()
		before, _ := l.m.KV.List("")
		if _, err := l.m.DrainNodeAt("a", version, "ops/alice", l.now); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
		if after, _ := l.m.KV.List(""); !reflect.DeepEqual(before, after) {
			t.Error("a refused drain changed the state")
		}
	}
	for name, change := range map[string]func(*lab){
		"new revision":      func(l *lab) { l.run(strings.Replace(app("shop", 3, 500, ""), "web:1", "web:2", 1)) },
		"new Box on it":     func(l *lab) { l.run(app("blog", 3, 500, "")) },
		"no room elsewhere": func(l *lab) { l.m.Nodes.Cordon("b"); l.m.Nodes.Cordon("c") },
		"drained already": func(l *lab) {
			st, err := l.m.DrainNode("a", "ops/bob")
			if err != nil {
				l.t.Fatal(err)
			}
			l.runOps(st.Operations, nil)
		},
		"an instance is not ready": func(l *lab) {
			all, revs, _ := l.m.assignments()
			for id, a := range all {
				if a.Node == "b" {
					a.Status.Ready = false
					l.m.writeAssignment(a, revs[id])
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := setup(t)
			p := l.preview("a")
			change(l)
			refused(t, l, p.Version, ErrStaleDrain)
		})
	}
	t.Run("an operation in progress", func(t *testing.T) {
		l := setup(t)
		l.applyDoc(strings.Replace(app("shop", 3, 500, ""), "web:1", "web:2", 1))
		p := l.preview("a")
		if !reflect.DeepEqual(p.Busy, []string{"shop"}) {
			t.Errorf("busy: %v", p.Busy)
		}
		refused(t, l, p.Version, ErrDrainBusy)
	})
	t.Run("no preview", func(t *testing.T) { refused(t, setup(t), "x", ErrStaleDrain) })
	t.Run("no node", func(t *testing.T) {
		l := setup(t)
		if _, err := l.m.DrainNodeAt("ghost", "x", "ops/alice", l.now); !errors.Is(err, store.ErrNotFound) {
			t.Error(err)
		}
	})
	t.Run("what does not matter", func(t *testing.T) {
		l := setup(t)
		p := l.preview("a")
		l.now = l.now.Add(10 * time.Second)
		l.workers() // heartbeats
		l.m.Nodes.Cordon("a")
		l.m.Nodes.Cordon("b") // c still has room
		if q := l.preview("a"); q.Version != p.Version {
			t.Errorf("another version:\n%+v\n%+v", p, q)
		}
		l.drainAndCompare("a", p)
	})
}

// Of two drains that need each other's node, only one starts.
func TestConcurrentDrainsDoNotCountOnEachOther(t *testing.T) {
	for range 10 {
		l := newLab(t, node("a", 2000), node("b", 2000))
		l.run(app("shop", 2, 500, ""))
		versions := map[string]string{"a": l.preview("a").Version, "b": l.preview("b").Version}
		var wg sync.WaitGroup
		var mu sync.Mutex
		errs := map[string]error{}
		for n, v := range versions {
			wg.Go(func() {
				_, err := l.m.DrainNodeAt(n, v, "ops/alice", l.now)
				mu.Lock()
				defer mu.Unlock()
				errs[n] = err
			})
		}
		wg.Wait()
		started := 0
		for n, err := range errs {
			nd, _ := l.m.Nodes.Get(n)
			if nd.Draining != (err == nil) {
				t.Errorf("%s: draining %v, %v", n, nd.Draining, err)
			}
			if err == nil {
				started++
			} else if !errors.Is(err, ErrStaleDrain) && !errors.Is(err, ErrDrainBusy) {
				t.Errorf("%s: %v", n, err)
			}
		}
		if started != 1 {
			t.Fatalf("%d drains started: %v", started, errs)
		}
	}
}

// Uncordon ends a drain part of the way: what is left stays, what has moved
// does not come back, and a preview from before is for another state.
func TestUncordonDuringADrain(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 0))
	l.run(app("shop", 4, 500, ""))
	l.setCPU("b", 4000)
	p := l.preview("a")
	st, err := l.m.DrainNodeAt("a", p.Version, "ops/alice", l.now)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		l.step()
	}
	during := l.preview("a")
	if !during.Draining || len(during.Busy) != 1 {
		t.Errorf("during the drain: %+v", during)
	}
	if _, err := l.m.Nodes.Uncordon("a"); err != nil {
		t.Fatal(err)
	}
	l.runOps(st.Operations, l.bounds(4, 6))
	got := l.live()
	if len(got["a"]) == 0 || len(got["b"]) == 0 || len(got["a"])+len(got["b"]) != 4 {
		t.Errorf("after uncordon: %d on a, %d on b", len(got["a"]), len(got["b"]))
	}
	for _, v := range []string{p.Version, during.Version} {
		if _, err := l.m.DrainNodeAt("a", v, "ops/alice", l.now); !errors.Is(err, ErrStaleDrain) {
			t.Errorf("an old preview: %v", err)
		}
	}
	l.drainAndCompare("a", l.preview("a"))
}

// A change that arrives between the check of a drain and its start waits: the
// drain that starts is the one that was checked.
func TestNothingChangesBetweenTheCheckAndTheDrain(t *testing.T) {
	apply := func(l *lab, doc string) error {
		b, err := manifest.Parse(strings.NewReader(doc))
		if err == nil {
			_, err = l.m.ApplyBox(b, "", "ops/bob")
		}
		return err
	}
	for name, change := range map[string]func(*lab) error{
		"new revision": func(l *lab) error { return apply(l, strings.Replace(app("shop", 2, 500, ""), "web:1", "web:2", 1)) },
		"new Box":      func(l *lab) error { return apply(l, app("blog", 2, 500, "")) },
		"delete":       func(l *lab) error { _, err := l.m.DeleteBox("shop", "", "ops/bob"); return err },
		"cordon":       func(l *lab) error { _, err := l.m.CordonNode("b"); return err },
		"uncordon":     func(l *lab) error { _, err := l.m.UncordonNode("c"); return err },
		"plain drain":  func(l *lab) error { _, err := l.m.DrainNode("b", "ops/bob"); return err },
		"fence":        func(l *lab) error { _, err := l.m.FenceNode("b", l.now, "ops/bob"); return err },
		"an agent that is too old": func(l *lab) error {
			l.m.Version = "v2.0.0"
			_, err := l.m.ReportStatus("b", cluster.Report{AgentVersion: "v1.0.0", At: l.now})
			if err == nil {
				return errors.New("it is compatible")
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, node("a", 2000), node("b", 2000), node("c", 2000))
			l.m.Nodes.Cordon("c")
			l.run(app("shop", 2, 500, ""))
			p := l.preview("a")
			// What the check read: the current revisions and the nodes.
			state := func() string {
				boxes, _ := l.m.KV.List("boxes/")
				nodes, _ := l.m.KV.List("nodes/")
				return fmt.Sprint(boxes, nodes)
			}
			done := make(chan error, 1)
			drainHook = func() {
				before := state()
				go func() { done <- change(l) }()
				time.Sleep(150 * time.Millisecond)
				if state() != before {
					t.Error("it changed between the check and the drain")
				}
			}
			defer func() { drainHook = nil }()
			if _, err := l.m.DrainNodeAt("a", p.Version, "ops/alice", l.now); err != nil {
				t.Error(err)
			}
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, operation.ErrTargetBusy) {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("it still waits after the drain has started")
			}
		})
	}
}
