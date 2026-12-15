package master

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/operation"
)

// runController starts a Controller for l and returns a stop function.
func runController(t *testing.T, l *lab, workers int) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var log bytes.Buffer
	var mu sync.Mutex
	c := &Controller{M: l.m, Workers: workers, Interval: 10 * time.Millisecond, Resync: time.Hour,
		Log: writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return log.Write(p) })}
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	// Wait until it listens for events.
	for l.m.kick.Load() == nil {
		time.Sleep(time.Millisecond)
	}
	return func() {
		cancel()
		<-done
		mu.Lock()
		defer mu.Unlock()
		if log.Len() > 0 {
			t.Logf("controller log:\n%s", log.String())
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// many Boxes applied while the controller runs all roll out: events (apply,
// status reports) drive them, with no resync.
func TestControllerRollsOutManyBoxes(t *testing.T) {
	l := newLab(t, node("a", 8000), node("b", 8000))
	stop := runController(t, l, 8)
	defer stop()
	const boxes = 30
	var ids []string
	for i := range boxes {
		ids = append(ids, l.applyDoc(web(fmt.Sprintf("b%02d", i), "")).ID)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		l.now = time.Now()
		l.workers()
		pending := 0
		for _, id := range ids {
			op, err := l.m.Operations.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if op.Phase == operation.Failed || op.Phase == operation.Aborted {
				t.Fatalf("%s: %s %s", id, op.Phase, op.Reason)
			}
			if op.Phase != operation.Succeeded {
				pending++
			}
		}
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d Boxes still rolling out", pending, boxes)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if open, _ := l.m.OpenBoxes(); len(open) != 0 {
		t.Errorf("open boxes after success: %v", open)
	}
	if more, err := l.m.ReconcileBox("b00", time.Now()); more || err != nil {
		t.Errorf("idle box: more=%v err=%v", more, err)
	}
}

// Boxes placed in parallel never take the same capacity twice.
func TestControllerNoOvercommit(t *testing.T) {
	l := newLab(t, node("a", 1000)) // room for 10 instances of 100m
	// Hold every placement between choosing a node and recording it, so
	// Boxes placed at once overlap: without the placement lock, they all
	// see the same free capacity.
	placeHook = func() { time.Sleep(20 * time.Millisecond) }
	defer func() { placeHook = nil }()
	stop := runController(t, l, 16)
	// One replica each: a Box placed succeeds and keeps its instance (a
	// Box that cannot be placed fails and stops only its own), so any
	// capacity taken twice stays visible.
	for i := range 20 {
		l.applyDoc(strings.Replace(web(fmt.Sprintf("c%02d", i), ""), "replicas: 2", "replicas: 1", 1))
	}
	for range 100 {
		l.now = time.Now()
		l.workers()
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	all, _, _ := l.m.assignments()
	var cpu int64
	live := 0
	for _, a := range all {
		if !a.Stop {
			cpu += a.Resources.CPUMillis
			live++
		}
	}
	if cpu > 1000 {
		t.Errorf("node a overcommitted: %dm of 1000m in %d instances", cpu, live)
	}
	if live != 10 {
		t.Errorf("%d instances placed, want the 10 that fit", live)
	}
}
