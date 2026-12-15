package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/volume"
)

// holdAPI is a master that answers with a fixed assignment list and records
// what the agent reports.
type holdAPI struct {
	list       api.AssignmentList
	status     []api.StatusReport
	reports    []api.InstanceReport
	stateCalls int
}

func (h *holdAPI) ReportStatus(_ context.Context, r api.StatusReport) error {
	h.status = append(h.status, r)
	return nil
}

func (h *holdAPI) Assignments(context.Context) (api.AssignmentList, error) { return h.list, nil }

func (h *holdAPI) ReportInstances(_ context.Context, r api.InstanceReport) (api.InstanceReportResult, error) {
	h.reports = append(h.reports, r)
	return api.InstanceReportResult{Accepted: len(r.Instances)}, nil
}

func (h *holdAPI) VolumeState(context.Context, api.VolumeStateRequest) (api.VolumeState, error) {
	h.stateCalls++
	return api.VolumeState{}, nil
}

// During a restore hold the agent starts no instance with volumes that is
// not already running, keeps the ones that are, still runs stateless work,
// deletes no volume copy, and reports what it runs unlisted and the copies
// it holds.
func TestAgentHonoursRestoreHold(t *testing.T) {
	ex := newFakeExec()
	ex.inst["pg-running"] = &ExecStatus{InstanceID: "pg-running", Phase: instance.PhaseReady, Ready: true}
	ex.inst["after-backup"] = &ExecStatus{InstanceID: "after-backup", Phase: instance.PhaseReady, Ready: true}
	h := &holdAPI{list: api.AssignmentList{RestoreHold: true, Items: []master.Assignment{
		{Assignment: cluster.Assignment{InstanceID: "pg-new", Volumes: []string{"data"}}},
		{Assignment: cluster.Assignment{InstanceID: "pg-running", Volumes: []string{"data2"}}},
		{Assignment: cluster.Assignment{InstanceID: "web"}},
	}}}
	store := volume.NewStore(t.TempDir(), volume.DirSubvolumer{})
	if _, err := store.Create(context.Background(), "data", "w1"); err != nil {
		t.Fatal(err)
	}
	s := &Syncer{API: h, Exec: ex, Version: "test",
		Moves:   &MoveCleanup{Store: &store, Node: "w1"},
		Volumes: &LocalVolumes{Store: store, Node: "w1"}}
	_ = s.Sync(context.Background())

	if slices.Contains(ex.started, "pg-new") {
		t.Error("a held instance with volumes was started")
	}
	if !slices.Contains(ex.started, "web") {
		t.Error("stateless work was held")
	}
	if st := ex.inst["pg-running"]; st.Phase != instance.PhaseReady {
		t.Errorf("a listed running instance was disturbed: %+v", st)
	}
	if h.stateCalls != 0 {
		t.Error("move cleanup ran during the hold")
	}
	if len(h.status) == 0 || !slices.Contains(h.status[0].Features, cluster.FeatureRestoreHold) {
		t.Errorf("heartbeat does not advertise the hold: %+v", h.status)
	}
	rep := h.reports[0]
	// Stop is asynchronous on a real executor; the fake stops at once, so
	// the unlisted instance is reported only while it still holds volumes.
	if rep.Volumes == nil || !slices.Equal(rep.Volumes, []string{"data"}) {
		t.Errorf("reported volumes %v", rep.Volumes)
	}
	var held string
	for _, st := range rep.Instances {
		if st.InstanceID == "pg-new" {
			held = st.Reason
		}
	}
	if held != "held after a control-plane restore" {
		t.Errorf("held instance reason %q", held)
	}

	// An unlisted instance that has not stopped is reported, so the master
	// does not count the node as confirmed.
	ex.inst["stuck"] = &ExecStatus{InstanceID: "stuck", Phase: instance.PhaseRunning}
	stopper := &stuckExec{fakeExec: ex, stuck: "stuck"}
	s.Exec = stopper
	_ = s.Sync(context.Background())
	if got := h.reports[len(h.reports)-1].Unlisted; !slices.Equal(got, []string{"stuck"}) {
		t.Errorf("unlisted = %v", got)
	}

	// Once the hold lifts, the instance starts and cleanup resumes.
	h.list.RestoreHold = false
	_ = s.Sync(context.Background())
	if !slices.Contains(ex.started, "pg-new") || h.stateCalls == 0 {
		t.Errorf("after the hold: started %v, cleanup calls %d", ex.started, h.stateCalls)
	}
}

// stuckExec never finishes stopping one instance.
type stuckExec struct {
	*fakeExec
	stuck string
}

func (s *stuckExec) Stop(ctx context.Context, id string) error {
	if id == s.stuck {
		return nil
	}
	return s.fakeExec.Stop(ctx, id)
}
