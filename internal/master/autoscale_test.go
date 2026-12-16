package master

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
)

const horizontal = "  scaling: {mode: horizontal, minReplicas: 1, maxReplicas: %d, targetCPUUtilization: 0.5}\n"

func hpaShop(replicas, maxReplicas int) string {
	return shop("1", replicas, fmt.Sprintf(horizontal, maxReplicas))
}

// settle steps until no Box has an operation in progress.
func (l *lab) settle() {
	l.t.Helper()
	for i := 0; i < 80; i++ {
		open, err := l.m.OpenBoxes()
		if err != nil {
			l.t.Fatal(err)
		}
		if len(open) == 0 {
			l.step()
			return
		}
		l.step()
	}
	l.t.Fatal("operations did not finish")
}

// scale reports CPU use, runs one autoscaler pass at now+d, and settles.
func (l *lab) scale(cores float64, d time.Duration) {
	l.t.Helper()
	l.cores, l.now = &cores, l.now.Add(d)
	l.workers()
	if err := l.m.ScaleWorkloads(l.now); err != nil {
		l.t.Fatal(err)
	}
	l.settle()
}

func (l *lab) replicas() (recorded, live int) {
	rec, _, err := l.m.getBox("shop")
	if err != nil {
		l.t.Fatal(err)
	}
	return rec.Bundle.Workloads[0].Spec.Replicas, len(l.ids())
}

func TestAutoscaleFromReportedCPU(t *testing.T) {
	l := newLab(t, node("a", 8000), node("b", 8000))
	l.until(l.applyDoc(hpaShop(2, 6)).ID, nil)

	// Without CPU samples nothing changes.
	l.cores = nil
	l.workers()
	if err := l.m.ScaleWorkloads(l.now); err != nil {
		t.Fatal(err)
	}
	if open, _ := l.m.OpenBoxes(); len(open) != 0 {
		t.Fatalf("scaled without samples: %v", open)
	}

	// 0.5 cores of a 500m request is 100% against a 50% target: double.
	l.scale(0.5, 15*time.Second)
	if rec, live := l.replicas(); rec != 4 || live != 4 {
		t.Fatalf("scale up: recorded %d, live %d, want 4", rec, live)
	}
	st := l.m.Autoscaler.Statuses()
	if len(st) != 1 || st[0].Workload != "shop/web" || st[0].Desired != 4 {
		t.Errorf("status: %+v", st)
	}

	// Applying the manifest again keeps the autoscaled count.
	r, err := l.m.ApplyBox(mustParse(t, hpaShop(2, 6)), "", "ops/ci")
	if err != nil {
		t.Fatal(err)
	}
	l.until(r.Operation.ID, nil)
	if rec, live := l.replicas(); r.Changed || rec != 4 || live != 4 {
		t.Fatalf("re-apply: changed %v, recorded %d, live %d", r.Changed, rec, live)
	}
	// A lower max bounds it at once.
	l.until(l.applyDoc(hpaShop(2, 3)).ID, nil)
	if rec, _ := l.replicas(); rec != 3 {
		t.Fatalf("max 3: recorded %d", rec)
	}

	// Low use scales down, but only after cooldown and stabilization.
	l.scale(0.05, 15*time.Second)
	if rec, _ := l.replicas(); rec != 3 {
		t.Fatalf("scaled down before the stabilization window: %d", rec)
	}
	for i := 0; i < 8; i++ {
		l.scale(0.05, time.Minute)
	}
	if rec, live := l.replicas(); rec != 1 || live != 1 {
		t.Fatalf("scale down: recorded %d, live %d, want 1", rec, live)
	}
}

// Samples older than HeartbeatGrace do not count.
func TestAutoscaleIgnoresStaleSamples(t *testing.T) {
	l := newLab(t, node("a", 8000))
	l.until(l.applyDoc(hpaShop(1, 4)).ID, nil)
	busy := 2.0
	l.cores = &busy
	l.workers()
	if err := l.m.ScaleWorkloads(l.now.Add(HeartbeatGrace + time.Second)); err != nil {
		t.Fatal(err)
	}
	if open, _ := l.m.OpenBoxes(); len(open) != 0 {
		t.Fatal("scaled on stale samples")
	}
}

// Workloads that leave horizontal scaling are forgotten.
func TestAutoscaleForgetsRemovedWorkloads(t *testing.T) {
	l := newLab(t, node("a", 8000))
	l.until(l.applyDoc(hpaShop(1, 4)).ID, nil)
	l.scale(0.25, 0)
	if len(l.m.Autoscaler.Statuses()) != 1 {
		t.Fatal("no status")
	}
	l.until(l.applyDoc(shop("1", 1, "  scaling: {mode: manual}\n")).ID, nil)
	if err := l.m.ScaleWorkloads(l.now); err != nil {
		t.Fatal(err)
	}
	if st := l.m.Autoscaler.Statuses(); len(st) != 0 {
		t.Fatalf("kept %+v", st)
	}
}

func mustParse(t *testing.T, doc string) *manifest.Bundle {
	t.Helper()
	b, err := manifest.Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A workload with no scaling section scales by default, up to 2 replicas;
// a changed replicas in the manifest applies as given.
func TestAutoscaleByDefault(t *testing.T) {
	l := newLab(t, node("a", 8000), node("b", 8000))
	l.until(l.apply("1", 1).ID, nil)

	l.scale(2, 15*time.Second) // far above target: bounded by the default max
	if rec, live := l.replicas(); rec != 2 || live != 2 {
		t.Fatalf("default scale up: recorded %d, live %d, want 2", rec, live)
	}
	// The same manifest again keeps the scaled count.
	l.until(l.apply("1", 1).ID, nil)
	if rec, _ := l.replicas(); rec != 2 {
		t.Fatalf("re-apply: recorded %d, want 2", rec)
	}
	// A new declared count is the operator's: it applies and raises the max.
	l.until(l.apply("1", 3).ID, nil)
	if rec, live := l.replicas(); rec != 3 || live != 3 {
		t.Fatalf("declared 3: recorded %d, live %d", rec, live)
	}
	// Mode manual keeps a fixed count whatever the load.
	l.until(l.applyDoc(shop("1", 1, "  scaling: {mode: manual}\n")).ID, nil)
	l.scale(2, 15*time.Second)
	if rec, _ := l.replicas(); rec != 1 {
		t.Fatalf("manual: recorded %d, want 1", rec)
	}
}
