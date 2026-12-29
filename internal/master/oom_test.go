package master

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/sdk"
)

// killed is what a worker reports for an instance that ended by SIGKILL.
func killed(a Assignment, oom bool) InstanceStatus {
	r := InstanceStatus{InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration, Phase: instance.PhaseFailed, VolumesUnmounted: true,
		Reason: "killed by SIGKILL", Exit: &instance.ExitStatus{Code: 137, Signal: "SIGKILL", OOMKilled: oom}}
	if oom {
		r.Reason = "killed: out of memory"
	}
	return r
}

func (l *lab) report(a Assignment, r InstanceStatus) []Rejected {
	l.t.Helper()
	n, err := l.m.Nodes.Get(a.Node)
	if err != nil {
		l.t.Fatal(err)
	}
	rej, err := l.m.ReportInstances(a.Node, n.FenceEpoch, []InstanceStatus{r}, l.now)
	if err != nil {
		l.t.Fatal(err)
	}
	if r.Phase == instance.PhaseFailed {
		l.lost[a.InstanceID] = true // the simulated worker goes on saying so
	}
	return rej
}

// of returns the instances of a workload that are not stopping.
func (l *lab) of(box, workload string) (out []Assignment) {
	all, _, _ := l.m.assignments()
	for _, a := range all {
		if a.Box == box && a.Workload == workload && !a.Stop {
			out = append(out, a)
		}
	}
	return out
}

func (l *lab) lastOOM(box, workload string) *OOMKill {
	l.t.Helper()
	wls, err := l.m.ListWorkloads()
	if err != nil {
		l.t.Fatal(err)
	}
	for _, w := range wls {
		if w.Box == box && w.Name == workload {
			return w.LastOOM
		}
	}
	l.t.Fatalf("no workload %s/%s", box, workload)
	return nil
}

func (l *lab) wantOOM(what, box, workload, instance string, at time.Time) {
	l.t.Helper()
	k := l.lastOOM(box, workload)
	switch {
	case instance == "" && k != nil:
		l.t.Errorf("%s: %+v", what, k)
	case instance != "" && (k == nil || k.Instance != instance || !k.ReportedAt.Equal(at)):
		l.t.Errorf("%s: %+v, want %s at %s", what, k, instance, at)
	}
}

func (l *lab) succeed(doc string) {
	l.t.Helper()
	if op := l.until(l.applyDoc(doc).ID, nil); op.Phase != operation.Succeeded {
		l.t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
}

// One kill can be read after the instance was replaced and forgotten, which
// takes less than the 15 seconds between two looks of a client.
func TestOOMSurvivesReplacement(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.succeed(shop("1", 1, ""))
	l.succeed(strings.ReplaceAll(shop("1", 1, ""), "shop", "other"))
	a := l.of("shop", "web")[0]
	l.wantOOM("before", "shop", "web", "", l.now)

	l.report(a, killed(a, false))
	l.wantOOM("a plain SIGKILL", "shop", "web", "", l.now)
	for i := 0; len(l.of("shop", "web")) != 1 || l.of("shop", "web")[0].InstanceID == a.InstanceID; i++ {
		if l.step(); i > 20 {
			t.Fatal("not replaced")
		}
	}
	l.step()

	a = l.of("shop", "web")[0]
	at := l.now
	l.report(a, killed(a, true))
	gone := func() bool {
		all, _, _ := l.m.assignments()
		_, there := all[a.InstanceID]
		live := l.of("shop", "web")
		return !there && len(live) == 1 && live[0].Status != nil && live[0].Status.Ready
	}
	for !gone() {
		if l.step(); l.now.Sub(at) > time.Minute {
			t.Fatal("not replaced")
		}
	}
	if d := l.now.Sub(at); d >= 15*time.Second {
		t.Errorf("replaced after %s: this does not test a quick replacement", d)
	}
	l.wantOOM("after the replacement", "shop", "web", a.InstanceID, at)
	if k := l.lastOOM("shop", "web"); k.Node != "a" || k.Revision != 1 {
		t.Errorf("kill: %+v", k)
	}
	l.wantOOM("the same workload of another Box", "other", "web", "", at)

	// A report that comes after the instance was forgotten is refused.
	l.now = l.now.Add(time.Minute)
	if rej := l.report(a, killed(a, true)); len(rej) != 1 {
		t.Errorf("a late report was taken: %+v", rej)
	}
	l.wantOOM("after a late report", "shop", "web", a.InstanceID, at)

	raw, _ := json.Marshal(l.lastOOM("other", "web"))
	wls, _ := l.m.ListWorkloads()
	if all, _ := json.Marshal(wls); string(raw) != "null" || strings.Count(string(all), "lastOOM") != 1 {
		t.Errorf("a workload without a kill must leave lastOOM out: %s", all)
	}
}

func TestOOMRepeatedAndDuplicateReports(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.succeed(shop("1", 3, ""))
	as := l.of("shop", "web")
	first, second := as[0], as[1]
	not := killed(first, true)
	not.Phase = instance.PhaseStopped
	l.report(first, not)
	l.wantOOM("one that stopped as asked", "shop", "web", "", l.now)
	t1 := l.now
	l.report(first, killed(first, true))
	l.now = l.now.Add(time.Second)
	l.report(first, killed(first, true))
	l.wantOOM("a duplicate keeps the time", "shop", "web", first.InstanceID, t1)

	stale := killed(second, true)
	stale.PlacementGeneration += 7
	if rej := l.report(second, stale); len(rej) != 1 {
		t.Errorf("another placement was taken: %+v", rej)
	}
	l.wantOOM("a report of another placement", "shop", "web", first.InstanceID, t1)

	l.now = l.now.Add(time.Second)
	t2 := l.now
	l.report(second, killed(second, true))
	l.wantOOM("a second kill", "shop", "web", second.InstanceID, t2)
	l.now = l.now.Add(time.Second)
	stopped := killed(first, true)
	stopped.Phase, stopped.Exit = instance.PhaseStopped, nil
	l.report(first, killed(first, true))
	l.report(first, stopped)
	l.report(first, killed(first, true))
	l.wantOOM("the first one again, also after another status", "shop", "web", second.InstanceID, t2)

	// The kill of an instance that is being stopped still counts.
	l.now = l.now.Add(time.Second)
	third, revs, _ := l.m.assignments()
	a := third[as[2].InstanceID]
	if err := l.m.stop(a, revs[a.InstanceID]); err != nil {
		t.Fatal(err)
	}
	l.report(a, killed(a, true))
	l.wantOOM("while stopping", "shop", "web", a.InstanceID, l.now)
}

// A worker that was cut off reports late: with its token if nobody fenced it.
func TestOOMReportedLate(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	l.succeed(shop("1", 1, ""))
	a := l.of("shop", "web")[0]
	n, _ := l.m.Nodes.Get(a.Node)
	l.now = l.now.Add(10 * time.Minute)
	l.report(a, killed(a, true))
	l.wantOOM("late", "shop", "web", a.InstanceID, l.now)
	if _, err := l.m.ReportInstances(a.Node, n.FenceEpoch+1, []InstanceStatus{killed(a, true)}, l.now); err == nil {
		t.Error("a report with another token was taken")
	}
}

func TestOOMIsolation(t *testing.T) {
	l := newLab(t, node("a", 8000))
	two := strings.Replace(shop("1", 1, ""), "{kind: Workload, name: web}", "{kind: Workload, name: web}, {kind: Workload, name: web-2}", 1)
	two += "---\napiVersion: kontiner.io/v1alpha1\nkind: Workload\nmetadata: {name: web-2}\nspec:\n  image: registry.lab.example/web:1\n  replicas: 1\n  resources: {requests: {cpu: 100m, memory: 64Mi}}\n"
	l.succeed(two)
	l.succeed(strings.ReplaceAll(shop("1", 1, ""), "shop", "shop-web"))
	a := l.of("shop", "web")[0]
	at := l.now
	l.report(a, killed(a, true))
	l.wantOOM("itself", "shop", "web", a.InstanceID, at)
	l.wantOOM("the other workload of the Box", "shop", "web-2", "", at)
	l.wantOOM("the same name in another Box", "shop-web", "web", "", at)
	b := l.of("shop-web", "web")[0]
	l.report(b, killed(b, true))

	// A deleted Box takes its kills with it, and no other's.
	op, err := l.m.DeleteBox("shop", "", "ops/alice")
	if err != nil {
		t.Fatal(err)
	}
	if op = l.until(op.ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("delete: %s", op.Reason)
	}
	l.succeed(two)
	l.wantOOM("a new Box with the name of the deleted one", "shop", "web", "", at)
	l.wantOOM("the Box that stayed", "shop-web", "web", b.InstanceID, at)
}

// The history of a CronJob says why a run failed.
func TestOOMOfCronJob(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["slow"] = "slow"
	l.succeed(cronDoc("*/5 * * * *", "slow", "", true))
	l.tick("*/5 * * * *")
	run := l.cronState().Runs[0].Instance
	all, _, _ := l.m.assignments()
	l.report(all[run], killed(all[run], true))
	if err := l.m.Reconcile(l.now); err != nil {
		t.Fatal(err)
	}
	if r := l.cronState().Runs[0]; r.Phase != RunFailed || r.Reason != "killed: out of memory" {
		t.Errorf("run: %+v", r)
	}
	if k, _ := l.m.lastOOMs(); len(k) != 0 {
		t.Errorf("kept as a workload's: %+v", k)
	}
}

// The events of a Box are its own, in the order of time, also when those of
// another Box came in between.
func TestBoxEvents(t *testing.T) {
	l := newLab(t, node("a", 4000))
	var kills []Assignment
	kill := func(box string) {
		l.now = l.now.Add(time.Second)
		as := l.of(box, "web")
		if len(as) != 1 {
			t.Fatalf("%s: %d instances", box, len(as))
		}
		l.report(as[0], killed(as[0], true))
		kills = append(kills, as[0])
	}
	other := func(tag string) string { return strings.ReplaceAll(shop(tag, 1, ""), "name: shop", "name: other") }
	for i := range 9 {
		tag := string(rune('1' + i))
		l.until(l.applyDoc(shop(tag, 1, "")).ID, nil)
		l.until(l.applyDoc(other(tag)).ID, nil)
	}
	kill("shop")
	kill("other")
	l.behave["bad"] = "fail"
	l.until(l.applyDoc(shop("bad", 1, "")).ID, nil)

	ops := map[string]string{}
	all, err := l.m.Operations.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range all {
		ops[op.ID] = op.Target
	}
	for i, box := range []string{"shop", "other"} {
		st, err := l.m.GetBoxStatus(box)
		if err != nil {
			t.Fatal(err)
		}
		types := map[string]int{}
		for j, e := range st.Events {
			types[e.Type]++
			switch {
			case j > 0 && e.Time.Before(st.Events[j-1].Time):
				t.Errorf("%s: out of order at %d", box, j)
			case e.Type == sdk.EventOutOfMemory:
				if e.Operation != "" || !strings.Contains(e.Message, kills[i].InstanceID) || !strings.HasPrefix(e.Message, "Workload web: ") {
					t.Errorf("%s: %+v", box, e)
				}
			case ops[e.Operation] != boxTarget(box):
				t.Errorf("%s has an event of %s: %+v", box, ops[e.Operation], e)
			}
		}
		if types[sdk.EventOutOfMemory] != 1 || types[sdk.EventStarted] == 0 || types[sdk.EventSucceeded] == 0 || len(st.Events) != maxBoxEvents {
			t.Errorf("%s: %v", box, types)
		}
		// The oldest are left out, not the newest. (Kills have the lab's clock.)
		for _, op := range all {
			if op.Target == boxTarget(box) && st.Events[len(st.Events)-1].Time.Before(op.UpdatedAt) {
				t.Errorf("%s: the end of %s is newer than the newest event", box, op.ID)
			}
		}
		if st.Events[0].Type == sdk.EventStarted && st.Events[0].Time.Equal(all[0].CreatedAt) {
			t.Errorf("%s: the oldest event is still there", box)
		}
		if (types[sdk.EventFailed] == 1) != (box == "shop") {
			t.Errorf("%s: %v", box, types)
		}
	}
}
