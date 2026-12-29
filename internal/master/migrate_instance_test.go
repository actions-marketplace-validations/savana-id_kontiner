package master

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/volume"
)

// The transfer itself is tested with real agents in internal/agent. Here the
// workers' reports are made up, one at a time.

const withData = "  volumes: [{name: data, mountPath: /data}]\n"

func moveNode(name string, vols ...string) cluster.Node {
	n := node(name, 4000, vols...)
	n.Features = []string{cluster.FeatureVolumeMove}
	return n
}

// migrating starts a migration of shop's instance from a to b.
func migrating(t *testing.T) (*lab, operation.Operation, string) {
	t.Helper()
	l := newLab(t, moveNode("a", "data"), moveNode("b"))
	doc := strings.Replace(shop("1", 1, withData), "{kind: Service, name: web}]", "{kind: Service, name: web}, {kind: Volume, name: data}]", 1)
	if op := l.until(l.applyDoc(doc).ID, nil); op.Phase != operation.Succeeded {
		t.Fatal(op.Reason)
	}
	ins, err := l.m.ListInstances()
	if err != nil || len(ins) != 1 || ins[0].Node != "a" {
		t.Fatalf("%+v %v", ins, err)
	}
	l.features()
	op, err := l.m.MigrateInstance(ins[0].ID, "b", "", "ops", l.now)
	if err != nil {
		t.Fatal(err)
	}
	return l, op, ins[0].ID
}

// features has the workers report that they can move volumes, which the
// lab's plain heartbeats do not.
func (l *lab) features() {
	l.t.Helper()
	nodes, _ := l.m.Nodes.List()
	for _, n := range nodes {
		if _, err := l.m.ReportStatus(n.Name, cluster.Report{AgentVersion: l.m.Version, FenceEpoch: n.FenceEpoch, At: l.now, Volumes: n.Volumes, FreeDiskBytes: 50 << 30, Features: []string{cluster.FeatureVolumeMove}}); err != nil {
			l.t.Fatal(err)
		}
	}
}

// pass is one round of the master at the current time.
func (l *lab) pass() {
	l.t.Helper()
	if err := l.m.Reconcile(l.now); err != nil {
		l.t.Fatal(err)
	}
}

// do has node finish its steps, and returns which ones.
func (l *lab) do(node string, change func(*MoveReport)) []string {
	l.t.Helper()
	tasks, err := l.m.MoveTasks(node)
	if err != nil {
		l.t.Fatal(err)
	}
	var did []string
	for _, x := range tasks {
		did = append(did, x.Step)
		r := MoveReport{Operation: x.Operation, Volume: x.Volume, Step: x.Step, Attempt: x.Attempt, Done: true,
			ID: "v1", Generation: 1, SizeBytes: 5 << 30, FreeBytes: 50 << 30, Digest: "same"}
		if change != nil {
			change(&r)
		}
		if err := l.m.ReportMoves(node, []MoveReport{r}, l.now); err != nil {
			l.t.Fatal(err)
		}
	}
	return did
}

func (l *lab) stage(op string, want MigrationStage) Migration {
	l.t.Helper()
	mg, err := l.m.GetMigration(op)
	if err != nil || mg.Stage != want {
		l.t.Fatalf("%+v %v, want stage %s", mg, err, want)
	}
	return mg
}

func (l *lab) owner() volume.Ownership {
	l.t.Helper()
	o, _, err := volume.LoadOwnership(l.m.KV, "data")
	if err != nil {
		l.t.Fatal(err)
	}
	return o
}

func TestMigrationOrder(t *testing.T) {
	l, op, old := migrating(t)
	l.pass()
	if as, _ := l.m.NodeAssignments("a"); as[0].Stop {
		t.Fatal("stopped before the volumes were checked")
	}
	if got := append(l.do("a", nil), l.do("b", nil)...); !slices.Equal(got, []string{StepCheckSource, StepCheckTarget}) {
		t.Fatal(got)
	}
	l.features()
	l.pass()
	mg := l.stage(op.ID, StageStop)
	if as, _, _ := l.m.HeldAssignments("b"); len(as) != 0 {
		t.Fatalf("the target was told of the instance too early: %+v", as)
	}
	// Its room is taken, though.
	n, _ := l.m.Nodes.Get("b")
	if x, err := l.m.WithAllocated(n); err != nil || x[0].Allocated.CPUMillis != 500 {
		t.Errorf("no room is reserved: %+v %v", x, err)
	}
	// Not one byte before the source confirms that the volume is released.
	l.unmount = false
	l.workers()
	l.pass()
	l.stage(op.ID, StageStop)
	if ts, _ := l.m.MoveTasks("a"); len(ts) != 0 {
		t.Fatal(ts)
	}
	l.unmount = true
	l.workers()
	l.pass() // the stopped instance is collected
	l.pass()
	l.stage(op.ID, StageCopy)
	if ok, err := l.m.MayStream("b", op.ID, "data", StepReceive, 1); !ok || err != nil {
		t.Error(ok, err)
	}
	for _, no := range []struct {
		node, step string
		attempt    int
	}{{"a", StepReceive, 1}, {"b", StepSend, 1}, {"a", StepSend, 2}, {"c", StepSend, 1}} {
		if ok, _ := l.m.MayStream(no.node, op.ID, "data", no.step, no.attempt); ok {
			t.Errorf("%+v may stream", no)
		}
	}
	// A worker that has no such step cannot report it.
	_ = l.m.ReportMoves("b", []MoveReport{{Operation: op.ID, Volume: "data", Step: StepSend, Attempt: 1, Done: true, Digest: "x"}}, l.now)
	l.do("a", nil)
	l.do("b", nil)
	l.pass()
	l.stage(op.ID, StageInstall)
	l.do("b", nil)
	l.pass()
	l.pass()
	l.stage(op.ID, StageStart)
	if o := l.owner(); o != (volume.Ownership{Owner: "a", Generation: 1}) {
		t.Errorf("the target owns the volume before the instance is ready: %+v", o)
	}
	as, _, _ := l.m.HeldAssignments("b")
	if len(as) != 1 || as[0].InstanceID != mg.NewInstance || as[0].VolumeGenerations["data"] != 2 || as[0].RevisionNum != 1 {
		t.Fatalf("%+v", as)
	}
	l.workers()
	l.pass()
	l.stage(op.ID, StageConfirm)
	if o := l.owner(); o != (volume.Ownership{Owner: "b", Generation: 2}) {
		t.Errorf("%+v", o)
	}
	if _, err := l.m.AbortOperation(op.ID, "late"); !errors.Is(err, ErrMigrationCommitted) {
		t.Errorf("aborted after the commit: %v", err)
	}
	if _, running, _ := l.m.VolumeState([]string{"data"}); !slices.Contains(running, op.ID) {
		t.Error("the source may delete its copy before the target has confirmed its own")
	}
	l.do("b", nil)
	l.pass()
	if o, _ := l.m.Operations.Get(op.ID); o.Phase != operation.Succeeded {
		t.Fatalf("%+v", o)
	}
	if _, running, _ := l.m.VolumeState([]string{"data"}); len(running) != 0 {
		t.Error(running)
	}
	if ins, _ := l.m.ListInstances(); len(ins) != 1 || ins[0].ID != mg.NewInstance || ins[0].ID == old {
		t.Errorf("%+v", ins)
	}
}

// Whatever step gets stuck, the migration ends, with the volume's owner and
// the instance on the same node.
func TestMigrationStuck(t *testing.T) {
	for _, stuck := range []MigrationStage{StageCheck, StageStop, StageCopy, StageInstall, StageStart, StageConfirm} {
		for _, abort := range []bool{false, true} {
			if abort && stuck.committed() {
				continue
			}
			t.Run(string(stuck)+map[bool]string{true: " aborted"}[abort], func(t *testing.T) {
				l, op, _ := migrating(t)
				at := func() MigrationStage { mg, _ := l.m.GetMigration(op.ID); return mg.Stage }
				passed := false
				for range 4000 {
					l.now = l.now.Add(5 * time.Second)
					l.pass()
					if o, _ := l.m.Operations.Get(op.ID); o.Phase.Terminal() {
						break
					}
					hold := !passed && at() == stuck
					if hold && abort {
						if _, err := l.m.AbortOperation(op.ID, "enough"); err != nil {
							t.Fatal(err)
						}
					}
					if at() != stuck && passed {
						hold = false
					}
					if at() == stuck {
						passed = true
						hold = true
					}
					l.unmount = !(hold && stuck == StageStop)
					l.behave["1"] = map[bool]string{true: "slow"}[hold && stuck == StageStart]
					l.workers()
					l.features()
					if !hold {
						l.do("a", nil)
						l.do("b", nil)
					}
				}
				o, _ := l.m.Operations.Get(op.ID)
				want, on := operation.Failed, "a"
				if abort {
					want = operation.Aborted
				}
				if stuck.committed() {
					want, on = operation.Succeeded, "b"
				}
				if o.Phase != want {
					t.Fatalf("%s: %s", o.Phase, o.Reason)
				}
				l.behave, l.unmount = map[string]string{}, true
				for range 5 {
					l.step()
				}
				ins, _ := l.m.ListInstances()
				if len(ins) != 1 || ins[0].Node != on || !ins[0].Ready {
					t.Errorf("%s\n%+v", o.Reason, ins)
				}
				if own := l.owner(); own.Owner != on && own.Owner != "" {
					t.Errorf("owner %+v", own)
				}
				if ts, _ := l.m.MoveTasks("a"); len(ts) != 0 {
					t.Error(ts)
				}
			})
		}
	}
}

// Before anything stops: the target has too little disk for what the source
// really holds, or its room was taken meanwhile.
func TestMigrationRechecks(t *testing.T) {
	for what, change := range map[string]func(l *lab){
		"insufficient disk": func(*lab) {},
		"cordoned":          func(l *lab) { _, _ = l.m.CordonNode("b") },
	} {
		t.Run(what, func(t *testing.T) {
			l, op, old := migrating(t)
			l.pass()
			l.do("a", nil)
			l.do("b", func(r *MoveReport) {
				if what == "insufficient disk" {
					r.FreeBytes = 6 << 30
				}
			})
			change(l)
			l.features()
			l.pass()
			l.workers()
			l.pass()
			o, _ := l.m.Operations.Get(op.ID)
			if o.Phase != operation.Failed || !strings.Contains(o.Reason, "still runs on a") {
				t.Fatalf("%+v", o)
			}
			if ins, _ := l.m.ListInstances(); len(ins) != 1 || ins[0].ID != old || !ins[0].Ready {
				t.Errorf("%+v", ins)
			}
		})
	}
}

// A step without progress is given up, and one with progress is not.
func TestMigrationPatience(t *testing.T) {
	l, op, _ := migrating(t)
	l.pass()
	l.do("a", nil)
	l.do("b", nil)
	l.features()
	l.pass()
	l.workers()
	l.pass() // the stopped instance is collected
	l.pass()
	l.stage(op.ID, StageCopy)
	for i := range 10 {
		l.now = l.now.Add(MigrationPatience * 9 / 10)
		if err := l.m.ReportMoves("a", []MoveReport{{Operation: op.ID, Volume: "data", Step: StepSend, Attempt: 1, Sent: int64(i + 1), Work: 1}}, l.now); err != nil {
			t.Fatal(err)
		}
		l.workers()
		l.pass()
	}
	if mg := l.stage(op.ID, StageCopy); mg.Attempt != 1 || mg.Volumes[0].SentBytes != 10 {
		t.Fatalf("%+v", mg)
	}
	l.now = l.now.Add(MigrationPatience + time.Second)
	l.workers()
	l.pass()
	if mg := l.stage(op.ID, StageCopy); mg.Attempt != 2 || mg.Volumes[0].SentBytes != 0 {
		t.Fatalf("%+v", mg)
	}
	// What the first attempt still says does not count.
	if err := l.m.ReportMoves("a", []MoveReport{{Operation: op.ID, Volume: "data", Step: StepSend, Attempt: 1, Done: true, Digest: "old"}}, l.now); err != nil {
		t.Fatal(err)
	}
	if mg := l.stage(op.ID, StageCopy); mg.Volumes[0].SourceDigest != "" {
		t.Errorf("%+v", mg)
	}
}

// A master that stops right after the commit goes on from there.
func TestMigrationCommitRepeats(t *testing.T) {
	l, op, _ := migrating(t)
	for range 20 {
		if mg, _ := l.m.GetMigration(op.ID); mg.Stage == StageConfirm {
			break
		}
		l.now = l.now.Add(time.Second)
		l.pass()
		l.workers()
		l.features()
		if mg, _ := l.m.GetMigration(op.ID); mg.Stage != StageConfirm {
			l.do("a", nil)
			l.do("b", nil)
		}
	}
	mg, rev, err := l.m.migration(op.ID)
	if err != nil || mg.Stage != StageConfirm {
		t.Fatalf("%+v %v", mg, err)
	}
	mg.Stage = StageCommit // the record as it was before the switch
	if _, err := l.m.putMigration(mg, rev); err != nil {
		t.Fatal(err)
	}
	l.pass()
	l.do("b", nil)
	l.pass()
	if o, _ := l.m.Operations.Get(op.ID); o.Phase != operation.Succeeded {
		t.Fatalf("%+v", o)
	}
	if o := l.owner(); o != (volume.Ownership{Owner: "b", Generation: 2}) {
		t.Errorf("%+v", o)
	}
}

// After a restore from a backup the record may be older than what the workers
// did, so a migration in it ends without telling them anything.
func TestMigrationAfterRestore(t *testing.T) {
	l, op, old := migrating(t)
	l.pass()
	mg, rev, err := l.m.migration(op.ID)
	if err != nil {
		t.Fatal(err)
	}
	mg.Epoch = 99
	if _, err := l.m.putMigration(mg, rev); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		if ts, err := l.m.MoveTasks(n); err != nil || len(ts) != 0 {
			t.Errorf("%s: %+v %v", n, ts, err)
		}
	}
	l.pass()
	if o, _ := l.m.Operations.Get(op.ID); o.Phase != operation.Failed || !strings.Contains(o.Reason, "restored") {
		t.Errorf("%+v", o)
	}
	if ins, _ := l.m.ListInstances(); len(ins) != 1 || ins[0].ID != old {
		t.Errorf("%+v", ins)
	}
}
