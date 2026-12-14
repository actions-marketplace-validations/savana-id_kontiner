package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/volume"
)

func TestSyncCleansUpInterruptedMoves(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	stores := map[string]*volume.Store{}
	syncers := map[string]*Syncer{}
	var log bytes.Buffer
	for _, name := range []string{"w1", "w2"} {
		dir := t.TempDir()
		if err := l.join(name, dir, nil); err != nil {
			t.Fatal(err)
		}
		vs := volume.NewStore(filepath.Join(dir, "volumes"), volume.DirSubvolumer{})
		stores[name] = &vs
		s := syncerFor(t, dir, newFakeExec(), &log)
		s.Moves = &MoveCleanup{Store: &vs, Snap: volume.DirSnapshotter{}, Node: name}
		syncers[name] = s
	}
	// pg-data moved w1 -> w2 (committed, source not yet removed).
	for _, n := range []string{"w1", "w2"} {
		if _, err := stores[n].Create(ctx, "pg-data", n); err != nil {
			t.Fatal(err)
		}
	}
	setOwner := func(name, node string, gen uint64) {
		b, _ := json.Marshal(volume.Ownership{Owner: node, Generation: gen})
		key := "volumeowner/" + name
		if it, err := l.m.KV.Get(key); err == nil {
			l.m.KV.Put(key, b, it.Revision)
		} else {
			l.m.KV.Put(key, b, 0)
		}
	}
	// w1 keeps the source at generation 1; w2 has the moved copy at 2.
	bump := func(s *volume.Store, name string, gen uint64) {
		p := filepath.Join(s.Path(name), "..", "volume.json")
		var v volume.Volume
		b, _ := os.ReadFile(p)
		json.Unmarshal(b, &v)
		v.Generation = gen
		b, _ = json.Marshal(v)
		os.WriteFile(p, b, 0o600)
	}
	bump(stores["w1"], "pg-data", 1)
	bump(stores["w2"], "pg-data", 2)
	setOwner("pg-data", "w2", 2)

	// A volume never moved (no ownership record) is never touched.
	if _, err := stores["w1"].Create(ctx, "cache", "w1"); err != nil {
		t.Fatal(err)
	}

	// A move that is still running has staging on w2 for "logs".
	mv, err := l.m.Operations.CreateRequest(operation.Request{Type: master.MoveOperation, Target: "workload/shop/db", Also: []string{"volume/logs"}})
	if err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(stores["w2"].Path("logs"), "..", "staging-"+mv.ID)
	os.MkdirAll(staging, 0o700)
	setOwner("logs", "w1", 1)

	for _, n := range []string{"w1", "w2"} {
		if err := syncers[n].Sync(ctx); err != nil {
			t.Fatalf("sync %s: %v", n, err)
		}
	}
	if !stores["w1"].Exists("cache") {
		t.Error("never-moved volume deleted")
	}
	if stores["w1"].Exists("pg-data") {
		t.Errorf("stale source on w1 kept:\n%s", log.String())
	}
	if !stores["w2"].Exists("pg-data") {
		t.Error("owner's copy deleted")
	}
	if _, err := os.Stat(staging); err != nil {
		t.Errorf("staging of a running move removed:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "volume pg-data: deleted stale copy") {
		t.Errorf("cleanup not logged:\n%s", log.String())
	}

	// The move ends: its staging goes on the next round.
	l.m.Operations.Advance(mv.ID, operation.Failed, "link down")
	syncers["w2"].Sync(ctx)
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Error("staging of a finished move kept")
	}

	// A copy newer than the record is reported to the operator, not deleted.
	setOwner("pg-data", "w1", 1)
	err = syncers["w2"].Sync(ctx)
	if err == nil || !strings.Contains(err.Error(), "conflict, not deleted") || !stores["w2"].Exists("pg-data") {
		t.Errorf("conflict: %v exists=%v", err, stores["w2"].Exists("pg-data"))
	}
}

// epochShift presents the agent with a control-plane epoch off by shift
// from the master's, and checks the agent echoes the one it was given.
type epochShift struct {
	*Master
	shift int64
	t     *testing.T
	seen  int64
}

func (e *epochShift) Assignments(ctx context.Context) (api.AssignmentList, error) {
	l, err := e.Master.Assignments(ctx)
	l.ControlPlaneEpoch += e.shift
	return l, err
}

func (e *epochShift) ReportStatus(ctx context.Context, r api.StatusReport) error {
	r.ControlPlaneEpoch -= e.shift
	return e.Master.ReportStatus(ctx, r)
}

func (e *epochShift) ReportInstances(ctx context.Context, r api.InstanceReport) (api.InstanceReportResult, error) {
	r.ControlPlaneEpoch -= e.shift
	return e.Master.ReportInstances(ctx, r)
}

func (e *epochShift) VolumeState(ctx context.Context, r api.VolumeStateRequest) (api.VolumeState, error) {
	e.seen = r.ControlPlaneEpoch
	r.ControlPlaneEpoch -= e.shift
	return e.Master.VolumeState(ctx, r)
}

func TestMoveCleanupSendsCurrentEpoch(t *testing.T) {
	l := newLab(t)
	dir := t.TempDir()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatal(err)
	}
	vs := volume.NewStore(filepath.Join(dir, "volumes"), volume.DirSubvolumer{})
	vs.Create(context.Background(), "cache", "w1")
	s := syncerFor(t, dir, newFakeExec(), nil)
	m := &epochShift{Master: s.API.(*Master), shift: 7, t: t}
	s.API = m
	s.Moves = &MoveCleanup{Store: &vs, Snap: volume.DirSnapshotter{}, Node: "w1"}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.seen != 7 {
		t.Errorf("volume-state sent epoch %d, want the listed 7", m.seen)
	}
}
