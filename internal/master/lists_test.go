package master

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
)

// manyBoxes returns a master with n Boxes, each with a workload of two
// instances, of which one is ready in every third Box, and an operation.
func manyBoxes(tb testing.TB, n int) *Master {
	tb.Helper()
	m, err := Bootstrap(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { m.Close() })
	if err := m.Nodes.Register(cluster.Node{Name: "a", Arch: "amd64", LastHeartbeat: time.Now()}); err != nil {
		tb.Fatal(err)
	}
	at := time.Now()
	put := func(key string, v any) {
		raw, err := json.Marshal(v)
		if err == nil {
			_, err = m.KV.Put(key, raw, -1)
		}
		if err != nil {
			tb.Error(err)
		}
	}
	var wg sync.WaitGroup
	const writers = 64
	for w := range writers {
		wg.Go(func() {
			for i := w; i < n; i += writers {
				box := fmt.Sprintf("box-%05d", i)
				put(boxKey(box), BoxRecord{Name: box, Revision: 2, UpdatedAt: at, Bundle: manifest.Bundle{Box: box,
					Workloads: []manifest.Named[manifest.WorkloadSpec]{{Name: "web", Spec: manifest.WorkloadSpec{Image: "registry.lab.example/web:1", Replicas: 2,
						Resources: manifest.Resources{Requests: manifest.ResourceList{CPU: "100m", Memory: "64Mi"}}}}}}})
				put(boxStateKey(box), BoxState{LastSucceededRevision: int64(i%2 + 1)})
				put("operations/"+box, operation.Operation{ID: box, Type: OpApplyBox, Target: boxTarget(box), Phase: operation.Succeeded, CreatedAt: at, UpdatedAt: at})
				for j := range 2 {
					id := fmt.Sprintf("%s-web-%d", box, j)
					ok := j == 0 || i%3 != 0
					phase := instance.PhaseReady
					if !ok {
						phase = instance.PhaseFailed
					}
					a := Assignment{Box: box, Workload: "web", RevisionNum: 2, CreatedAt: at,
						Status: &InstanceStatus{InstanceID: id, Phase: phase, Ready: ok, ReportedAt: at}}
					a.InstanceID, a.Node = id, "a"
					put(assignKey(id), a)
				}
			}
		})
	}
	wg.Wait()
	return m
}

// The lists count what is in each Box, and only that.
func TestListsOfManyBoxes(t *testing.T) {
	m := manyBoxes(t, 100)
	boxes, err := m.ListBoxes()
	if err != nil {
		t.Fatal(err)
	}
	workloads, err := m.ListWorkloads()
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes) != 100 || len(workloads) != 100 {
		t.Fatalf("%d Boxes, %d workloads", len(boxes), len(workloads))
	}
	for i := range 100 {
		name, want := fmt.Sprintf("box-%05d", i), 2
		if i%3 == 0 {
			want = 1
		}
		if b := boxes[i]; b.Name != name || b.Instances != 2 || b.Ready != want || b.LastSucceededRevision != int64(i%2+1) || b.LastOperation != name {
			t.Errorf("Box %+v, want %d ready", b, want)
		}
		if w := workloads[i]; w.Box != name || w.Name != "web" || w.Instances != 2 || w.Ready != want {
			t.Errorf("workload %+v, want %d ready", w, want)
		}
	}
}

// 10,000 Boxes with 20,000 instances: each list in well under a second.
func BenchmarkLists(b *testing.B) {
	m := manyBoxes(b, 10_000)
	b.Run("Boxes", func(b *testing.B) {
		for b.Loop() {
			if l, err := m.ListBoxes(); err != nil || len(l) != 10_000 {
				b.Fatal(len(l), err)
			}
		}
	})
	b.Run("Workloads", func(b *testing.B) {
		for b.Loop() {
			if l, err := m.ListWorkloads(); err != nil || len(l) != 10_000 {
				b.Fatal(len(l), err)
			}
		}
	})
	b.Run("Instances", func(b *testing.B) {
		for b.Loop() {
			l, err := m.ListInstances()
			if err != nil || len(l) != 20_000 {
				b.Fatal(len(l), err)
			}
			raw, _ := json.Marshal(l)
			b.ReportMetric(float64(len(raw))/1e6, "MB")
		}
	})
}
