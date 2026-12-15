package master

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/version"
)

// live returns the instances assigned (not stopping) per node.
func (l *lab) live() map[string][]Assignment {
	all, _, _ := l.m.assignments()
	out := map[string][]Assignment{}
	for _, a := range all {
		if !a.Stop {
			out[a.Node] = append(out[a.Node], a)
		}
	}
	return out
}

// runOps steps until every listed operation is terminal.
func (l *lab) runOps(ids []string, inv func()) {
	l.t.Helper()
	for _, id := range ids {
		if op := l.until(id, inv); op.Phase != operation.Succeeded {
			l.t.Fatalf("operation %s: %s %s", id, op.Phase, op.Reason)
		}
	}
}

func TestDrainMovesStatelessInstancesAway(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	if op := l.until(l.apply("1", 2).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	victim := "a"
	if len(l.live()["a"]) == 0 {
		victim = "b"
	}
	other := map[string]string{"a": "b", "b": "a"}[victim]
	st, err := l.m.DrainNode(victim, "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	if st.Done || len(st.Operations) != 1 {
		t.Fatalf("drain started: %+v", st)
	}
	// At least one instance stays ready while they move.
	l.runOps(st.Operations, l.bounds(1, 4))
	if got := l.live(); len(got[victim]) != 0 || len(got[other]) != 2 {
		t.Fatalf("after drain: %d on %s, %d on %s", len(got[victim]), victim, len(got[other]), other)
	}
	if st, _ := l.m.DrainStatus(victim); !st.Done || len(st.Remaining) != 0 {
		t.Errorf("drain status: %+v", st)
	}
	// Nothing new lands on a draining node, and uncordon clears the drain.
	if n, _ := l.m.Nodes.Get(victim); n.Schedulable() {
		t.Error("draining node is schedulable")
	}
	if n, err := l.m.Nodes.Uncordon(victim); err != nil || !n.Schedulable() {
		t.Errorf("uncordon: %+v %v", n, err)
	}
}

func TestDrainLeavesStatefulInstancesWithTheirData(t *testing.T) {
	l := newLab(t, node("a", 4000, "data"), node("b", 4000))
	if op := l.until(l.applyDoc(statefulDoc("1")).ID, l.single); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	before := l.live()["a"]
	st, err := l.m.DrainNode("a", "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	l.runOps(st.Operations, l.single)
	after := l.live()["a"]
	if len(after) != 1 || after[0].InstanceID != before[0].InstanceID {
		t.Fatalf("stateful instance was moved or stopped: %v -> %v", before, after)
	}
	st, _ = l.m.DrainStatus("a")
	if !st.Done || len(st.Remaining) != 1 || st.Remaining[0].Blocked != BlockedByVolumes {
		t.Errorf("drain status: %+v", st)
	}
}

func TestFenceReplacesStatelessAndUnfenceNeedsEvidence(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	if op := l.until(l.apply("1", 1).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	victim := "a"
	if len(l.live()["a"]) == 0 {
		victim = "b"
	}
	other := map[string]string{"a": "b", "b": "a"}[victim]
	old := l.live()[victim][0]
	n, err := l.m.FenceNode(victim, l.now, "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	if !n.Fenced || n.FenceInfo == nil || !slices.Equal(n.FenceInfo.Instances, []string{old.InstanceID}) {
		t.Fatalf("fence record: %+v", n)
	}
	box, _ := l.m.GetBoxStatus("shop")
	ops, _ := l.m.Operations.List()
	var open string
	for _, op := range ops {
		if !op.Phase.Terminal() {
			open = op.ID
		}
	}
	if open == "" {
		t.Fatalf("fence started no converge operation (box %+v)", box)
	}
	l.runOps([]string{open}, nil)
	if got := l.live(); len(got[other]) != 1 || len(got[victim]) != 0 {
		t.Fatalf("after fence: %v", got)
	}
	// Unfencing needs a method and evidence covering what was fenced.
	if _, err := l.m.UnfenceNode(victim, cluster.StopEvidence{Method: "stop"}, "ops/alice"); !errors.Is(err, cluster.ErrInsufficientEvidence) {
		t.Errorf("unfence without evidence: %v", err)
	}
	if _, err := l.m.UnfenceNode(victim, cluster.StopEvidence{Method: "guess", StoppedInstances: []string{old.InstanceID}}, "ops/alice"); !errors.Is(err, cluster.ErrInsufficientEvidence) {
		t.Errorf("unfence with an unknown method: %v", err)
	}
	n, err = l.m.UnfenceNode(victim, cluster.StopEvidence{Method: "power", StoppedInstances: []string{old.InstanceID}}, "ops/alice")
	if err != nil || n.Fenced || !n.Cordoned || n.Schedulable() {
		t.Errorf("unfence: %+v %v", n, err)
	}
}

// confirmAll has every unfenced node confirm to the restore hold with the
// volumes it holds, like an agent's instance report.
func (l *lab) confirmAll(except ...string) {
	l.t.Helper()
	nodes, _ := l.m.Nodes.List()
	for _, n := range nodes {
		if n.Fenced || slices.Contains(except, n.Name) {
			continue
		}
		if err := l.m.ConfirmAfterRestore(n.Name, nil, append([]string{}, n.Volumes...), l.now); err != nil {
			l.t.Fatal(err)
		}
	}
}

func TestRestoreHoldDelaysVolumesUntilWorkersConfirm(t *testing.T) {
	l := newLab(t, node("a", 4000, "data"), node("b", 4000))
	if err := beginRestoreHold(l.m.KV, 2, l.now); err != nil {
		t.Fatal(err)
	}
	stateful := l.applyDoc(statefulDoc("1"))
	stateless := l.apply("1", 1)
	l.runOps([]string{stateless.ID}, nil)
	for i := 0; i < 5; i++ {
		l.step()
	}
	if got := l.live(); len(got["a"]) != 0 && got["a"][0].Box == "db" {
		t.Fatal("a workload with volumes was placed during the hold")
	}
	st, _ := l.m.GetBoxStatus("db")
	if !strings.Contains(strings.Join(memberReasons(st.Members), " "), "held after a control-plane restore") {
		t.Errorf("no hold reason: %+v", st.Members)
	}
	hs, _ := l.m.RestoreHoldStatus()
	if !hs.Active || !slices.Equal(hs.Waiting, []string{"a", "b"}) {
		t.Fatalf("hold status: %+v", hs)
	}
	if _, err := l.m.ReleaseRestoreHold(false); !errors.Is(err, ErrHoldNotClear) {
		t.Errorf("release while waiting: %v", err)
	}
	// A node that still runs something the restored state does not list,
	// or does not know its volumes, does not confirm.
	l.m.ConfirmAfterRestore("a", []string{"inst-after-backup"}, []string{"data"}, l.now)
	l.m.ConfirmAfterRestore("b", nil, nil, l.now)
	if hs, _ := l.m.RestoreHoldStatus(); len(hs.Waiting) != 2 {
		t.Fatalf("unsafe reports confirmed: %+v", hs)
	}
	l.confirmAll()
	singleDB := func() {
		all, _, _ := l.m.assignments()
		nodes, _, _ := l.m.nodeMap()
		n := 0
		for _, a := range all {
			if s := trusted(a, nodes); a.Box == "db" && (s == nil || !s.Phase.Terminal() || !s.VolumesUnmounted) {
				n++
			}
		}
		if n > 1 {
			t.Fatalf("%d instances may hold the volume at once", n)
		}
	}
	if op := l.until(stateful.ID, singleDB); op.Phase != operation.Succeeded {
		t.Fatalf("stateful after the hold: %s %s", op.Phase, op.Reason)
	}
	if held, _ := l.m.RestoreHoldActive(); held {
		t.Error("a clear hold did not lift")
	}
}

func memberReasons(ms []deploy.Member) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Reason)
	}
	return out
}

func TestRestoreHoldKeepsConflictsForTheOperator(t *testing.T) {
	// The restored state ran the volume on a; b holds a copy too (it was
	// moved there after the backup).
	l := newLab(t, node("a", 4000, "data"), node("b", 4000, "data"), node("c", 4000))
	if err := beginRestoreHold(l.m.KV, 2, l.now); err != nil {
		t.Fatal(err)
	}
	l.confirmAll("c")
	l.step()
	hs, _ := l.m.RestoreHoldStatus()
	if !hs.Active || len(hs.Conflicts) != 1 || !strings.Contains(hs.Conflicts[0], "copies on [a b]") || !slices.Equal(hs.Waiting, []string{"c"}) {
		t.Fatalf("hold status: %+v", hs)
	}
	// c is gone: fencing it stops the wait for it, the conflict remains.
	if _, err := l.m.FenceNode("c", l.now, "ops/alice"); err != nil {
		t.Fatal(err)
	}
	l.step()
	if hs, _ := l.m.RestoreHoldStatus(); !hs.Active || len(hs.Waiting) != 0 || len(hs.Conflicts) != 1 {
		t.Fatalf("after fencing c: %+v", hs)
	}
	// The operator checked: force lifts it.
	if _, err := l.m.ReleaseRestoreHold(true); err != nil {
		t.Fatal(err)
	}
	if held, _ := l.m.RestoreHoldActive(); held {
		t.Error("forced release left the hold")
	}
}

func TestRestoreHoldSendsNoVolumeWorkToOldAgents(t *testing.T) {
	l := newLab(t, node("a", 4000, "data"))
	if op := l.until(l.applyDoc(statefulDoc("1")).ID, l.single); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	if err := beginRestoreHold(l.m.KV, 2, l.now); err != nil {
		t.Fatal(err)
	}
	as, held, err := l.m.HeldAssignments("a")
	if err != nil || !held || len(as) != 0 {
		t.Fatalf("old agent during the hold: %v held=%v %v", as, held, err)
	}
	if _, err := l.m.ReportStatus("a", cluster.Report{AgentVersion: l.m.Version, At: l.now, Features: []string{cluster.FeatureRestoreHold}}); err != nil {
		t.Fatal(err)
	}
	if as, _, _ := l.m.HeldAssignments("a"); len(as) != 1 {
		t.Errorf("agent with the hold feature: %v", as)
	}
}

func TestRestoreRefusesAgentsThatCannotHold(t *testing.T) {
	dir := t.TempDir()
	m, err := Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, n := range []cluster.Node{
		{Name: "old", AgentVersion: version.Version, LastHeartbeat: now},
		{Name: "new", AgentVersion: version.Version, LastHeartbeat: now, Features: []string{cluster.FeatureRestoreHold}},
		{Name: "never-ran"},
	} {
		if err := m.Nodes.Register(n); err != nil {
			t.Fatal(err)
		}
	}
	var backup bytes.Buffer
	if err := Backup(dir, &backup); err != nil {
		t.Fatal(err)
	}
	m.Close()
	raw := backup.Bytes()
	problems, err := CheckRestore(bytes.NewReader(raw))
	if err != nil || len(problems) != 1 || !strings.HasPrefix(problems[0], "old:") {
		t.Fatalf("check: %v %v", problems, err)
	}
	if _, err := Restore(dir, bytes.NewReader(raw)); !errors.Is(err, ErrRestoreUnsafe) {
		t.Fatalf("restore with an old agent: %v", err)
	}
	epoch, err := RestoreChecked(dir, StoreOptions{}, bytes.NewReader(raw), RestoreOptions{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	m, err = Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	hs, err := m.RestoreHoldStatus()
	if err != nil || !hs.Active || hs.Hold.Epoch != epoch {
		t.Errorf("hold after restore: %+v %v", hs, err)
	}
}
