package sdk_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/sdk"
)

// A client reads the last out-of-memory kill of a workload through the API.
func TestLastOOM(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "1.0", 1)), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := op.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil || done.Phase != sdk.PhaseSucceeded {
		t.Fatalf("wait = %+v, %v", done, err)
	}
	wls, err := op.ListWorkloads(ctx)
	if err != nil || len(wls) != 1 || wls[0].LastOOM != nil {
		t.Fatalf("before: %+v %v", wls, err)
	}
	as, err := cl.m.NodeAssignments("w1")
	if err != nil || len(as) == 0 {
		t.Fatal(as, err)
	}
	n, err := cl.m.Nodes.Get("w1")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if _, err := cl.m.ReportInstances("w1", n.FenceEpoch, []master.InstanceStatus{{InstanceID: as[0].InstanceID, PlacementGeneration: as[0].PlacementGeneration,
		Phase: instance.PhaseFailed, Exit: &instance.ExitStatus{Code: 137, Signal: "SIGKILL", OOMKilled: true}}}, at); err != nil {
		t.Fatal(err)
	}
	if wls, err = op.ListWorkloads(ctx); err != nil || len(wls) != 1 || wls[0].LastOOM == nil {
		t.Fatalf("after: %+v %v", wls, err)
	}
	if k := *wls[0].LastOOM; k.Instance != as[0].InstanceID || k.Node != "w1" || k.Revision != 1 || !k.ReportedAt.Equal(at) {
		t.Errorf("kill = %+v", k)
	}
}
